// Copyright (C) 2026 Tencent. All rights reserved.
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

//! Control sockets never wait for a full frame or writable peer on a worker.

use std::collections::HashMap;
use std::io::{self, ErrorKind};
use std::net::TcpStream;
use std::os::fd::{AsRawFd, RawFd};
use std::sync::atomic::Ordering;
use std::sync::Arc;
use std::time::{Duration, Instant};

use super::{exec, lock, observe, watch, wire, Conn, PoolShared, Step, Target};
use wire::Pdu;

#[derive(Default)]
pub(super) struct Frames {
    buf: Vec<u8>,
    offset: usize,
    sending: bool,
}

impl Frames {
    fn interest(&self) -> i32 {
        let ready = if self.sending {
            libc::EPOLLOUT
        } else {
            libc::EPOLLIN
        };
        ready | libc::EPOLLONESHOT
    }

    // Read exactly one frame, never consuming bytes destined for an I/O worker.
    fn receive(&mut self, fd: RawFd) -> io::Result<Option<Pdu>> {
        if self.buf.is_empty() {
            self.buf.resize(8, 0);
        }
        loop {
            if !self.transfer(fd)? {
                return Ok(None);
            }
            // Connect is the only supported control request with inline
            // data. Do not reserve a data-plane-sized buffer for a partial PDU.
            let (hlen, plen) = wire::pdu_lengths(&self.buf, wire::MAX_TRANSFER)?;
            if plen - hlen > 1024 {
                return Err(ErrorKind::InvalidData.into());
            }
            if plen > self.buf.len() {
                self.buf.resize(plen, 0);
                continue;
            }
            let data = self.buf.split_off(hlen);
            let pdu = wire::parse_pdu(self.buf[0], self.buf[1], &self.buf, data)?;
            self.buf.clear();
            self.offset = 0;
            return Ok(Some(pdu));
        }
    }

    fn flush(&mut self, fd: RawFd) -> io::Result<bool> {
        if self.sending {
            if !self.transfer(fd)? {
                return Ok(false);
            }
            self.buf.clear();
            self.offset = 0;
            self.sending = false;
        }
        Ok(true)
    }

    fn transfer(&mut self, fd: RawFd) -> io::Result<bool> {
        while self.offset < self.buf.len() {
            let part = &mut self.buf[self.offset..];
            // SAFETY: part is valid for the duration of the syscall. The
            // connection owns fd and EPOLLONESHOT serializes its operations.
            let n = unsafe {
                if self.sending {
                    libc::send(
                        fd,
                        part.as_ptr().cast(),
                        part.len(),
                        libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL,
                    )
                } else {
                    libc::recv(fd, part.as_mut_ptr().cast(), part.len(), libc::MSG_DONTWAIT)
                }
            };
            if n == 0 {
                return Err(ErrorKind::UnexpectedEof.into());
            }
            if n < 0 {
                let err = io::Error::last_os_error();
                match err.kind() {
                    ErrorKind::Interrupted => continue,
                    ErrorKind::WouldBlock => return Ok(false),
                    _ => return Err(err),
                }
            }
            self.offset += n as usize;
        }
        Ok(true)
    }
}

struct Handshake {
    stream: TcpStream,
    target: Arc<Target>,
    deadline: Instant,
    expect_connect: bool,
    frames: Frames,
}

#[derive(Default)]
pub(super) struct Handshakes {
    next: u32,
    // None reserves the admission slot while a worker owns the handshake.
    pending: HashMap<u32, Option<Handshake>>,
}

impl PoolShared {
    pub(in crate::frontend::nvme) fn accept(
        &self,
        stream: TcpStream,
        target: Arc<Target>,
        limit: usize,
    ) -> io::Result<()> {
        stream.set_nodelay(true)?;
        stream.set_nonblocking(true)?;
        let mut hs = lock(&self.handshakes);
        if hs.pending.len() >= limit {
            return Err(io::Error::new(
                ErrorKind::WouldBlock,
                "handshake queue full",
            ));
        }
        // Generation zero is reserved for handshakes, not registered queues.
        while hs.pending.contains_key(&hs.next) {
            hs.next = hs.next.wrapping_add(1);
        }
        let id = hs.next;
        hs.next = id.wrapping_add(1);
        watch(
            self.control.as_raw_fd(),
            libc::EPOLL_CTL_ADD,
            stream.as_raw_fd(),
            id.into(),
            libc::EPOLLIN | libc::EPOLLONESHOT,
        )?;
        hs.pending.insert(
            id,
            Some(Handshake {
                stream,
                target,
                deadline: Instant::now() + Duration::from_secs(30),
                expect_connect: false,
                frames: Frames::default(),
            }),
        );
        Ok(())
    }

    pub(super) fn expire_handshakes(&self, now: Instant) {
        lock(&self.handshakes)
            .pending
            .retain(|_, entry| entry.as_ref().is_none_or(|h| h.deadline > now));
    }

    pub(super) fn advance_handshake(self: &Arc<Self>, token: u64) {
        let id = token as u32;
        let Some(h) = lock(&self.handshakes)
            .pending
            .get_mut(&id)
            .and_then(Option::take)
        else {
            return;
        };
        // Neither network progress nor backend.open may hold the registry lock.
        let result = h.advance(self);
        let mut hs = lock(&self.handshakes);
        hs.pending.remove(&id);
        let result = result.and_then(|pending| {
            let Some(h) = pending else { return Ok(()) };
            watch(
                self.control.as_raw_fd(),
                libc::EPOLL_CTL_MOD,
                h.stream.as_raw_fd(),
                token,
                h.frames.interest(),
            )?;
            hs.pending.insert(id, Some(h));
            Ok(())
        });
        drop(hs);
        if let Err(err) = result {
            observe::info(format_args!("nvme handshake failed: {err}"));
        }
    }
}

impl Handshake {
    fn advance(mut self, pool: &Arc<PoolShared>) -> io::Result<Option<Self>> {
        let fd = self.stream.as_raw_fd();
        let max = self.target.max_transfer();
        loop {
            if Instant::now() >= self.deadline || pool.stop.load(Ordering::Acquire) {
                return Err(ErrorKind::TimedOut.into());
            }
            if !self.frames.flush(fd)? {
                return Ok(Some(self));
            }
            let Some(pdu) = self.frames.receive(fd)? else {
                return Ok(Some(self));
            };
            match pdu {
                Pdu::IcReq {
                    pfv: 0,
                    hpda: 0,
                    digest: 0,
                } if !self.expect_connect => {
                    self.frames
                        .buf
                        .extend_from_slice(&wire::build_icresp(max as u32));
                    self.frames.sending = true;
                    self.expect_connect = true;
                }
                Pdu::Capsule { sqe, data } if self.expect_connect => {
                    watch(pool.control.as_raw_fd(), libc::EPOLL_CTL_DEL, fd, 0, 0)?;
                    let result = self.target.connect(&sqe, &data);
                    // Opening the backend may have outlasted the deadline.
                    if Instant::now() >= self.deadline || pool.stop.load(Ordering::Acquire) {
                        if let Some(queue) = result.queue {
                            pool.release_unregistered(&self.target, queue);
                        }
                        return Err(ErrorKind::TimedOut.into());
                    }
                    let mut sqhd = 0;
                    let q = result.queue.as_ref();
                    // The only previous output is the 128-byte ICResp. Fail
                    // closed on a failed Connect CQE and roll back ownership.
                    let sent = wire::send_completion_with_max(
                        fd,
                        q.map_or(0, |q| q.qid),
                        &mut sqhd,
                        q.map_or(2, |q| q.depth),
                        q.is_some_and(|q| q.sqhd_disabled),
                        result.cid,
                        result.dw0,
                        0,
                        result.status,
                        &[],
                        max,
                    );
                    let Some(mut queue) = result.queue else {
                        return sent.map(|_| None);
                    };
                    if sent.is_err() || result.status != 0 {
                        pool.release_unregistered(&self.target, queue);
                        return sent.map(|_| None);
                    }
                    queue.sqhd = sqhd;
                    if let Err(err) = self.stream.set_nonblocking(queue.qid == 0) {
                        pool.release_unregistered(&self.target, queue);
                        return Err(err);
                    }
                    pool.register(self.stream.into(), self.target, queue)?;
                    return Ok(None);
                }
                _ => {
                    return Err(io::Error::new(
                        ErrorKind::InvalidData,
                        "invalid NVMe handshake",
                    ))
                }
            }
        }
    }
}

pub(super) fn dispatch_admin(pool: &PoolShared, conn: &Conn) -> io::Result<()> {
    debug_assert_eq!(conn.queue.qid, 0);
    let fd = conn.fd.as_raw_fd();
    let max = conn.target.max_transfer();
    let mut runtime = lock(&conn.runtime);
    let super::Runtime { admin, sqhd, .. } = &mut *runtime;
    let closing = || pool.stop.load(Ordering::Acquire) || conn.closing.load(Ordering::Acquire);
    for _ in 0..pool.conn_batch {
        if closing() {
            return Ok(());
        }
        if !admin.flush(fd)? {
            break;
        }
        let Some(pdu) = admin.receive(fd)? else {
            break;
        };
        let Pdu::Capsule { sqe, .. } = pdu else {
            return Err(ErrorKind::InvalidData.into());
        };
        conn.queue.controller.note_activity();
        match exec::admin_capsule(&conn.target, &conn.queue.controller, &sqe) {
            Step::Idle => continue,
            Step::Response {
                cid,
                dw0,
                dw1,
                status,
                data,
                ..
            } => {
                wire::encode_completion(
                    0,
                    sqhd,
                    conn.queue.depth,
                    conn.queue.sqhd_disabled,
                    cid,
                    dw0,
                    dw1,
                    status,
                    &data,
                    max,
                    |slices| {
                        for slice in slices {
                            admin.buf.extend_from_slice(slice);
                        }
                        Ok(())
                    },
                )?;
                admin.sending = true;
                if !admin.flush(fd)? {
                    break;
                }
            }
            _ => return Err(ErrorKind::InvalidData.into()),
        }
    }
    if closing() {
        return Ok(());
    }
    watch(
        pool.control.as_raw_fd(),
        libc::EPOLL_CTL_MOD,
        fd,
        conn.token,
        admin.interest(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;
    use std::os::unix::net::UnixStream;

    #[test]
    fn backpressured_reply_resumes_without_losing_the_next_capsule() {
        let (server, mut client) = UnixStream::pair().unwrap();
        let fd = server.as_raw_fd();
        let size: libc::c_int = 4096;
        // SAFETY: size is a valid socket option value for this open socket.
        let rc = unsafe {
            libc::setsockopt(
                fd,
                libc::SOL_SOCKET,
                libc::SO_SNDBUF,
                (&size as *const libc::c_int).cast(),
                std::mem::size_of_val(&size) as libc::socklen_t,
            )
        };
        assert_eq!(rc, 0);
        let expected: Vec<_> = (0..wire::MAX_TRANSFER).map(|i| i as u8).collect();
        let mut frames = Frames {
            buf: expected.clone(),
            offset: 0,
            sending: true,
        };
        assert!(!frames.flush(fd).unwrap());
        assert_ne!(frames.interest() & libc::EPOLLOUT, 0);
        let mut sqe = [0; 64];
        sqe[0] = 0x18;
        wire::send_capsule_cmd(client.as_raw_fd(), &sqe, &[]).unwrap();
        client
            .set_read_timeout(Some(Duration::from_secs(2)))
            .unwrap();
        let mut received = vec![0; expected.len()];
        let mut start = 0;
        while frames.sending {
            let end = frames.offset;
            assert!(end > start);
            client.read_exact(&mut received[start..end]).unwrap();
            start = end;
            frames.flush(fd).unwrap();
        }
        client.read_exact(&mut received[start..]).unwrap();
        assert_eq!(received, expected);
        assert_ne!(frames.interest() & libc::EPOLLIN, 0);
        assert!(matches!(frames.receive(fd).unwrap(),
            Some(Pdu::Capsule { sqe: got, .. }) if sqe == got));
    }
}
