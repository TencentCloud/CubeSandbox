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
use std::task::Poll;
use std::time::{Duration, Instant};

use super::{
    exec, lock, observe, watch, wire, AttachedQueue, Conn, HandshakeError, PoolShared, Step, Target,
};
use wire::Pdu;

// Keep room for Identify plus framing, not a connection's peak Get Log size.
const RETAIN_FRAME_BYTES: usize = 8 * 1024;
const MAX_HANDSHAKE_PAYLOAD: usize = 1024;

enum Incoming {
    Handshake,
    Admin { max_transfer: usize },
}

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
    fn receive(&mut self, fd: RawFd, incoming: Incoming) -> io::Result<Option<Pdu>> {
        if self.buf.is_empty() {
            self.buf.resize(8, 0);
        }
        if !self.transfer(fd, 8)? {
            return Ok(None);
        }
        let max = match incoming {
            Incoming::Handshake => wire::MAX_TRANSFER,
            Incoming::Admin { max_transfer } => max_transfer,
        };
        let (hlen, plen) = wire::pdu_lengths(&self.buf, max)?;
        let buffered = match incoming {
            Incoming::Handshake if plen - hlen <= MAX_HANDSHAKE_PAYLOAD => plen,
            Incoming::Handshake => {
                return Err(io::Error::new(
                    ErrorKind::InvalidData,
                    format!(
                        "handshake payload of {} bytes exceeds {MAX_HANDSHAKE_PAYLOAD} bytes",
                        plen - hlen
                    ),
                ))
            }
            // Admin dispatch only consumes the SQE. Drain inline data before
            // replying, even for unsupported commands such as Firmware Download.
            Incoming::Admin { .. } if self.buf[0] == wire::CAPSULE_CMD => hlen,
            Incoming::Admin { .. } => {
                return Err(io::Error::new(
                    ErrorKind::InvalidData,
                    format!("unexpected Admin PDU type {:#x}", self.buf[0]),
                ))
            }
        };
        self.buf.resize(buffered, 0);
        if !self.transfer(fd, plen)? {
            return Ok(None);
        }
        let data = self.buf.split_off(hlen);
        let pdu = wire::parse_pdu(self.buf[0], self.buf[1], &self.buf, data)?;
        self.buf.clear();
        self.offset = 0;
        Ok(Some(pdu))
    }

    fn append(&mut self, slices: &[io::IoSlice<'_>]) -> io::Result<()> {
        self.buf.reserve(slices.iter().map(|s| s.len()).sum());
        for slice in slices {
            self.buf.extend_from_slice(slice);
        }
        self.sending = true;
        Ok(())
    }

    fn flush(&mut self, fd: RawFd) -> io::Result<bool> {
        if self.sending {
            if !self.transfer(fd, self.buf.len())? {
                return Ok(false);
            }
            if self.buf.capacity() > RETAIN_FRAME_BYTES {
                self.buf = Vec::new();
            } else {
                self.buf.clear();
            }
            self.offset = 0;
            self.sending = false;
        }
        Ok(true)
    }

    fn transfer(&mut self, fd: RawFd, end: usize) -> io::Result<bool> {
        let mut scratch;
        while self.offset < end {
            // offset counts wire bytes including discarded Admin payload, so
            // a short read resumes exactly where the previous worker stopped.
            let part = if self.offset < self.buf.len() {
                let limit = end.min(self.buf.len());
                &mut self.buf[self.offset..limit]
            } else {
                debug_assert!(!self.sending);
                scratch = [0u8; 4096];
                let len = (end - self.offset).min(scratch.len());
                &mut scratch[..len]
            };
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
    phase: Phase,
    frames: Frames,
}

enum Phase {
    IcReq,
    Connect,
    // The queue belongs to the handshake until the entire CQE is sent.
    Reply(Option<AttachedQueue>),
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
    ) -> Result<(), HandshakeError> {
        let _ = stream.set_nodelay(true);
        stream
            .set_nonblocking(true)
            .map_err(HandshakeError::Setup)?;
        let mut hs = lock(&self.handshakes);
        if hs.pending.len() >= limit {
            return Err(HandshakeError::QueueFull);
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
        )
        .map_err(HandshakeError::Setup)?;
        hs.pending.insert(
            id,
            Some(Handshake {
                stream,
                target,
                deadline: Instant::now() + Duration::from_secs(30),
                phase: Phase::IcReq,
                frames: Frames::default(),
            }),
        );
        Ok(())
    }

    pub(super) fn expire_handshakes(&self, now: Instant) {
        let stopping = self.stop.load(Ordering::Acquire);
        let mut expired = Vec::new();
        lock(&self.handshakes).pending.retain(|_, entry| {
            if let Some(h) = entry.take_if(|h| stopping || h.deadline <= now) {
                expired.push(h);
                return false;
            }
            true
        });
        // Releasing an attached queue can close peers. Never hold the
        // admission lock across rollback or socket teardown.
        for h in expired {
            h.rollback(self);
        }
    }

    pub(super) fn advance_handshake(self: &Arc<Self>, token: u64) {
        let id = token as u32;
        let Some(mut h) = lock(&self.handshakes)
            .pending
            .get_mut(&id)
            .and_then(Option::take)
        else {
            return;
        };
        // Neither network progress nor backend.open may hold the registry lock.
        let progress = h.advance(self);
        let mut hs = lock(&self.handshakes);
        let result = match progress {
            Poll::Ready(result) => result,
            Poll::Pending => match watch(
                self.control.as_raw_fd(),
                libc::EPOLL_CTL_MOD,
                h.stream.as_raw_fd(),
                token,
                h.frames.interest(),
            ) {
                Ok(()) => {
                    hs.pending.insert(id, Some(h));
                    return;
                }
                Err(err) => Err(err),
            },
        };
        hs.pending.remove(&id);
        drop(hs);
        let result = match result {
            Err(err) => {
                h.rollback(self);
                Err(err)
            }
            Ok(Some(queue)) => self.register(h.stream.into(), h.target, queue),
            Ok(None) => Ok(()),
        };
        if let Err(err) = result {
            observe::handshake_failed("nvme", &err);
        }
    }
}

impl Handshake {
    fn rollback(self, pool: &PoolShared) {
        if let Phase::Reply(Some(queue)) = self.phase {
            pool.release_unregistered(&self.target, queue);
        }
    }

    // Return the queue only once the reply has drained and the socket is
    // ready for registration. A rejected Connect sends its CQE but no queue.
    fn advance(&mut self, pool: &PoolShared) -> Poll<io::Result<Option<AttachedQueue>>> {
        let fd = self.stream.as_raw_fd();
        let max = self.target.max_transfer();
        loop {
            if Instant::now() >= self.deadline || pool.stop.load(Ordering::Acquire) {
                return Poll::Ready(Err(ErrorKind::TimedOut.into()));
            }
            if !self.frames.flush(fd)? {
                return Poll::Pending;
            }
            if let Phase::Reply(queue) = &mut self.phase {
                watch(pool.control.as_raw_fd(), libc::EPOLL_CTL_DEL, fd, 0, 0)?;
                if queue.as_ref().is_some_and(|q| q.qid != 0) {
                    self.stream.set_nonblocking(false)?;
                }
                return Poll::Ready(Ok(queue.take()));
            }
            let Some(pdu) = self.frames.receive(fd, Incoming::Handshake)? else {
                return Poll::Pending;
            };
            match pdu {
                Pdu::IcReq {
                    pfv: 0,
                    hpda: 0,
                    digest: 0,
                } if matches!(self.phase, Phase::IcReq) => {
                    self.frames
                        .buf
                        .extend_from_slice(&wire::build_icresp(max as u32));
                    self.frames.sending = true;
                    self.phase = Phase::Connect;
                }
                Pdu::Capsule { sqe, data } if matches!(self.phase, Phase::Connect) => {
                    let result = self.target.connect(&sqe, &data);
                    self.phase = Phase::Reply(result.queue);
                    let mut failed_sqhd = 0;
                    let (qid, depth, disabled, sqhd) = match &mut self.phase {
                        Phase::Reply(Some(q)) => {
                            debug_assert_eq!(result.status, 0);
                            (q.qid, q.depth, q.sqhd_disabled, &mut q.sqhd)
                        }
                        _ => (0, 2, false, &mut failed_sqhd),
                    };
                    wire::encode_completion(
                        qid,
                        sqhd,
                        depth,
                        disabled,
                        result.cid,
                        result.dw0,
                        0,
                        result.status,
                        &[],
                        max,
                        |slices| self.frames.append(slices),
                    )?;
                    // Loop back through the deadline check after backend.open.
                }
                _ => {
                    return Poll::Ready(Err(io::Error::new(
                        ErrorKind::InvalidData,
                        "invalid NVMe handshake",
                    )))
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
        let Some(pdu) = admin.receive(fd, Incoming::Admin { max_transfer: max })? else {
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
                cache: None,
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
                    |slices| admin.append(slices),
                )?;
                exec::recycle_response_buf(data);
                if !admin.flush(fd)? {
                    break;
                }
            }
            _ => {
                return Err(io::Error::new(
                    ErrorKind::InvalidData,
                    format!("unexpected execution step for Admin opcode {:#04x}", sqe[0]),
                ))
            }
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

    const ADMIN: Incoming = Incoming::Admin {
        max_transfer: wire::MAX_TRANSFER,
    };

    #[test]
    fn unexpected_admin_pdu_reports_type_but_clean_close_is_eof() {
        let (server, client) = UnixStream::pair().unwrap();
        let fd = server.as_raw_fd();
        wire::send_h2c(client.as_raw_fd(), 1, 0, 0, &[], true).unwrap();
        let err = Frames::default().receive(fd, ADMIN).unwrap_err();
        assert_eq!(err.kind(), ErrorKind::InvalidData);
        assert!(err.to_string().contains("0x6"));

        let (server, client) = UnixStream::pair().unwrap();
        drop(client);
        let err = Frames::default()
            .receive(server.as_raw_fd(), ADMIN)
            .unwrap_err();
        assert_eq!(err.kind(), ErrorKind::UnexpectedEof);
    }

    #[test]
    fn fragmented_admin_payload_is_drained_without_buffering_or_overread() {
        let (server, client) = UnixStream::pair().unwrap();
        let fd = server.as_raw_fd();
        let mut frames = Frames::default();
        let mut header = [0; 72];
        header[..4].copy_from_slice(&[wire::CAPSULE_CMD, 0, 72, 72]);
        header[4..8].copy_from_slice(&(72u32 + 8192).to_le_bytes());
        header[8] = 0x11;
        wire::send_all(client.as_raw_fd(), &header).unwrap();
        wire::send_all(client.as_raw_fd(), &[1; 5000]).unwrap();
        assert!(frames.receive(fd, ADMIN).unwrap().is_none());
        assert_eq!(frames.offset, 72 + 5000);
        assert!(frames.buf.capacity() <= 128);
        wire::send_all(client.as_raw_fd(), &[2; 8192 - 5000]).unwrap();
        wire::send_capsule_cmd(client.as_raw_fd(), &[0; 64], &[]).unwrap();
        assert!(matches!(frames.receive(fd, ADMIN).unwrap(),
            Some(Pdu::Capsule { sqe, data }) if sqe[0] == 0x11 && data.is_empty()));
        assert!(matches!(frames.receive(fd, ADMIN).unwrap(),
            Some(Pdu::Capsule { sqe, .. }) if sqe == [0; 64]));

        // Connect still rejects the same oversized payload from the header alone.
        wire::send_all(client.as_raw_fd(), &header).unwrap();
        let err = frames.receive(fd, Incoming::Handshake).unwrap_err();
        assert_eq!(err.kind(), ErrorKind::InvalidData);
        assert!(err.to_string().contains("8192 bytes exceeds 1024 bytes"));
    }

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
        assert!(frames.buf.capacity() <= RETAIN_FRAME_BYTES);
        assert!(matches!(frames.receive(fd, ADMIN).unwrap(),
            Some(Pdu::Capsule { sqe: got, .. }) if sqe == got));
    }
}
