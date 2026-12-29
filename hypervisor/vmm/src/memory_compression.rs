// Copyright © 2026 Tencent Corporation
//
// SPDX-License-Identifier: Apache-2.0
//
//! Guest memory compressed by a process beside the hypervisor.
//!
//! A snapshot of type `compressed-dirty` keeps a base memory image and, as a
//! compressed image, only the pages the VM modified since. That image is
//! written by a process beside the hypervisor, which on a snapshot reads the
//! modified pages of this process where they lie, through `/proc/<pid>/mem`.
//! On a restore the base image is mapped as guest memory as for any snapshot,
//! and the same process decodes the modified pages and writes them over that
//! mapping before the VM starts. This module is the link to that process over
//! a Unix socket.

use std::io::{self, Read};
use std::mem::size_of;
use std::os::unix::ffi::OsStrExt;
use std::os::unix::io::{AsRawFd, FromRawFd, RawFd};
use std::os::unix::net::UnixStream;
use std::path::Path;

/// The head of every message to the other process, all little-endian: `magic`,
/// `version`, the number of regions, the size of this part, the size of the
/// guest memory and a reserved word, then one `(address, length, offset)`
/// triple per region. `cubeiaa` reads the message as little-endian, as here.
const VERSION: u32 = 1;
const HEAD_BYTES: u32 = 32;
const REGION_BYTES: usize = 24;

#[derive(Debug)]
pub enum Error {
    /// No region of guest memory to write the decoded pages into.
    NoRegions,
    /// The other process cannot be reached on its socket.
    Connect(io::Error),
    /// The request cannot be handed to the other process, or it does not answer.
    HandOver(String),
    /// The other process answered that it did not do what was asked, and why.
    Answer(String),
}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Error::NoRegions => write!(
                f,
                "no region of guest memory to write the decoded pages into"
            ),
            Error::Connect(e) => write!(f, "cannot reach the process that fills the memory: {e}"),
            Error::HandOver(s) => write!(
                f,
                "cannot send the request to the process beside the hypervisor: {s}"
            ),
            Error::Answer(s) => write!(
                f,
                "the process beside the hypervisor did not do what was asked: {s}"
            ),
        }
    }
}

impl std::error::Error for Error {}

pub type Result<T> = std::result::Result<T, Error>;

/// Send `bytes` as one message.
fn send_message(stream: &UnixStream, bytes: &[u8]) -> io::Result<()> {
    match unsafe {
        libc::send(
            stream.as_raw_fd(),
            bytes.as_ptr() as *const libc::c_void,
            bytes.len(),
            libc::MSG_NOSIGNAL,
        )
    } {
        n if n == bytes.len() as isize => Ok(()),
        n if n >= 0 => Err(io::Error::new(
            io::ErrorKind::WriteZero,
            "the message to the process beside the hypervisor was cut short",
        )),
        _ => Err(io::Error::last_os_error()),
    }
}

/// Connect to the socket of the process beside the hypervisor. That process
/// waits on a sequenced packet socket, so that one message carries the whole
/// request; `std` has none, so the socket is made here. A `UnixStream` is
/// only a descriptor, and serves to send and receive on it.
fn connect_seqpacket(socket: &Path) -> io::Result<UnixStream> {
    let path = socket.as_os_str().as_bytes();
    let mut address: libc::sockaddr_un = unsafe { std::mem::zeroed() };
    if path.len() >= address.sun_path.len() || path.contains(&0) {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            format!("{} is not a path a Unix socket can have", socket.display()),
        ));
    }
    address.sun_family = libc::AF_UNIX as libc::sa_family_t;
    for (i, byte) in path.iter().enumerate() {
        address.sun_path[i] = *byte as libc::c_char;
    }
    // SAFETY: the call only returns a descriptor.
    let fd = unsafe { libc::socket(libc::AF_UNIX, libc::SOCK_SEQPACKET | libc::SOCK_CLOEXEC, 0) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fd` is a fresh descriptor of a socket, and it is closed with `stream` should the connect fail.
    let stream = unsafe { UnixStream::from_raw_fd(fd as RawFd) };
    // SAFETY: `address` is a sockaddr_un as long as the call reads, with a family and a terminated path.
    let rc = unsafe {
        libc::connect(
            fd,
            &address as *const libc::sockaddr_un as *const libc::sockaddr,
            size_of::<libc::sockaddr_un>() as libc::socklen_t,
        )
    };
    if rc < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(stream)
}

/// "LZCS": what the hypervisor sends to have the pages the VM modified
/// compressed where they lie, for a snapshot that stores only them.
const SNAP_MAGIC: u32 = 0x5343_5A4C;
/// "LZCD": what the hypervisor sends to have the pages the VM modified
/// written into the base memory it maps, before the VM starts.
const SNAP_DIRTY_MAGIC: u32 = 0x445A_434C;
/// Maximum number of `(address, length, offset)` ranges sent in one sequenced
/// packet message for a dirty-page snapshot or restore (`cubeiaa_snap.h`).
pub const DIRTY_MAX_REGIONS: usize = 2048;
/// The one byte the other process sends back when it did what was asked.
const DONE: u8 = b'R';
/// The one byte it sends back when it did not, before the reason.
const REFUSED: u8 = b'E';

/// What the other process answers: `DONE`, or `REFUSED` and then the reason.
fn read_answer(link: &mut UnixStream) -> std::result::Result<(), String> {
    let mut answer = [0u8; 1];
    link.read_exact(&mut answer)
        .map_err(|e| format!("no answer: {e}"))?;
    if answer[0] == DONE {
        return Ok(());
    }
    if answer[0] != REFUSED {
        return Err(format!("unexpected answer 0x{:02x}", answer[0]));
    }
    let mut reason = [0u8; 255];
    let mut reason = match link.read(&mut reason) {
        Ok(0) | Err(_) => String::new(),
        Ok(n) => String::from_utf8_lossy(&reason[..n])
            .trim_end_matches('\0')
            .to_string(),
    };
    if reason.is_empty() {
        reason.push_str("no reason given");
    }
    Err(reason)
}

/// Have the pages the VM modified compressed where they lie by `cubeiaa snap`:
/// `ranges` may be empty (a VM that modified nothing) and `image_bytes`
/// carries the full size of the guest memory image.
pub fn compress_what_changed(
    socket: &Path,
    ranges: &[(u64, u64, u64)],
    image_bytes: u64,
) -> Result<()> {
    let mut message = Vec::with_capacity(HEAD_BYTES as usize + ranges.len() * REGION_BYTES);
    message.extend_from_slice(&SNAP_MAGIC.to_le_bytes());
    message.extend_from_slice(&VERSION.to_le_bytes());
    message.extend_from_slice(&(ranges.len() as u32).to_le_bytes());
    message.extend_from_slice(&HEAD_BYTES.to_le_bytes());
    message.extend_from_slice(&image_bytes.to_le_bytes());
    message.extend_from_slice(&0u64.to_le_bytes());
    for &(address, length, offset) in ranges {
        message.extend_from_slice(&address.to_le_bytes());
        message.extend_from_slice(&length.to_le_bytes());
        message.extend_from_slice(&offset.to_le_bytes());
    }

    let mut link = connect_seqpacket(socket).map_err(Error::Connect)?;
    send_message(&mut link, &message).map_err(|e| Error::HandOver(e.to_string()))?;
    read_answer(&mut link).map_err(Error::Answer)
}

/// Have `cubeiaa serve` write the compressed modified pages into this
/// process's already-mapped guest memory (`MAP_PRIVATE` over the base image)
/// before the VM starts. `regions` names where each range of the image is
/// mapped in this process: `(address, length, offset)`.
pub fn fill_what_changed(
    socket: &Path,
    regions: &[(u64, u64, u64)],
    image_bytes: u64,
) -> Result<()> {
    if regions.is_empty() {
        return Err(Error::NoRegions);
    }
    let mut message = Vec::with_capacity(HEAD_BYTES as usize + regions.len() * REGION_BYTES);
    message.extend_from_slice(&SNAP_DIRTY_MAGIC.to_le_bytes());
    message.extend_from_slice(&VERSION.to_le_bytes());
    message.extend_from_slice(&(regions.len() as u32).to_le_bytes());
    message.extend_from_slice(&HEAD_BYTES.to_le_bytes());
    message.extend_from_slice(&image_bytes.to_le_bytes());
    message.extend_from_slice(&0u64.to_le_bytes());
    for &(address, length, offset) in regions {
        message.extend_from_slice(&address.to_le_bytes());
        message.extend_from_slice(&length.to_le_bytes());
        message.extend_from_slice(&offset.to_le_bytes());
    }

    let mut link = connect_seqpacket(socket).map_err(Error::Connect)?;
    send_message(&link, &message).map_err(|e| Error::HandOver(e.to_string()))?;

    // Before writing to /proc/<pid>/mem, `cubeiaa serve` may send one or
    // more 'M' batches naming (hva, len) spans to remap as anonymous
    // MAP_PRIVATE pages so writing them does not trigger CoW reads of the base
    // file from disk. Answer 'K' to each batch until 'R' (done) or 'E' (error).
    let mut rbuf = vec![0u8; 8 + DIRTY_MAX_REGIONS * 16];
    loop {
        let n = unsafe {
            libc::recv(
                link.as_raw_fd(),
                rbuf.as_mut_ptr() as *mut libc::c_void,
                rbuf.len(),
                0,
            )
        };
        if n < 0 {
            let e = io::Error::last_os_error();
            if e.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(Error::Answer(format!("no answer: {e}")));
        }
        let n = n as usize;
        if n == 0 {
            return Err(Error::Answer("no answer: connection closed".to_string()));
        }
        match rbuf[0] {
            DONE => return Ok(()),
            REFUSED => {
                let mut reason = [0u8; 255];
                let mut text = match link.read(&mut reason) {
                    Ok(0) | Err(_) => String::new(),
                    Ok(m) => String::from_utf8_lossy(&reason[..m])
                        .trim_end_matches('\0')
                        .to_string(),
                };
                if text.is_empty() {
                    text.push_str("no reason given");
                }
                return Err(Error::Answer(text));
            }
            b'M' => {
                if n < 8 {
                    return Err(Error::Answer("truncated map-anon request".to_string()));
                }
                let count = u32::from_le_bytes(rbuf[4..8].try_into().unwrap()) as usize;
                if count > DIRTY_MAX_REGIONS || n != 8 + count * 16 {
                    return Err(Error::Answer(format!(
                        "malformed map-anon request: count={count}, bytes={n}"
                    )));
                }
                for i in 0..count {
                    let off = 8 + i * 16;
                    let hva = u64::from_le_bytes(rbuf[off..off + 8].try_into().unwrap());
                    let len = u64::from_le_bytes(rbuf[off + 8..off + 16].try_into().unwrap());
                    let valid = len > 0
                        && ((hva | len) & 4095) == 0
                        && regions.iter().any(|&(r_hva, r_len, _)| {
                            hva >= r_hva
                                && hva
                                    .checked_add(len)
                                    .map_or(false, |end| end <= r_hva + r_len)
                        });
                    if !valid {
                        return Err(Error::Answer(format!(
                            "map-anon range 0x{hva:x}+0x{len:x} is outside guest memory"
                        )));
                    }
                    // SAFETY: `hva..hva+len` lies inside an existing guest RAM
                    // MAP_PRIVATE mapping and is page-aligned; replacing it
                    // with MAP_PRIVATE|MAP_ANONYMOUS avoids CoW disk reads.
                    let ptr = unsafe {
                        libc::mmap(
                            hva as *mut libc::c_void,
                            len as usize,
                            libc::PROT_READ | libc::PROT_WRITE,
                            libc::MAP_PRIVATE | libc::MAP_ANONYMOUS | libc::MAP_FIXED,
                            -1,
                            0,
                        )
                    };
                    if ptr == libc::MAP_FAILED {
                        return Err(Error::Answer(format!(
                            "mmap(MAP_FIXED|MAP_ANONYMOUS) 0x{hva:x}+0x{len:x}: {}",
                            io::Error::last_os_error()
                        )));
                    }
                }
                send_message(&link, b"K").map_err(|e| Error::HandOver(e.to_string()))?;
            }
            other => {
                return Err(Error::Answer(format!("unexpected answer 0x{other:02x}")));
            }
        }
    }
}

/// Coalesce adjacent `(hva, length, file_offset)` spans within the same
/// contiguous host mapping when the count exceeds `max`, increasing the
/// allowed gap by powers of two from one page up until the count fits.
pub fn coalesce_dirty_spans(spans: Vec<(u64, u64, u64)>, max: usize) -> Vec<(u64, u64, u64)> {
    if spans.len() <= max {
        return spans;
    }
    let mut cur = spans;
    let mut gap_limit: u64 = 4096;
    while cur.len() > max {
        let mut next: Vec<(u64, u64, u64)> = Vec::with_capacity(cur.len());
        for (hva, len, off) in cur {
            if let Some(last) = next.last_mut() {
                let last_end_off = last.2 + last.1;
                let last_end_hva = last.0 + last.1;
                // Two spans lie in the same contiguous host mapping iff the
                // gap in HVA equals the gap in image offset.
                if off >= last_end_off && hva >= last_end_hva {
                    let gap = off - last_end_off;
                    if hva - last_end_hva == gap && gap <= gap_limit {
                        last.1 = (off + len) - last.2;
                        continue;
                    }
                }
            }
            next.push((hva, len, off));
        }
        cur = next;
        if gap_limit == u64::MAX {
            break;
        }
        gap_limit = gap_limit.saturating_mul(2);
    }
    cur
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn coalesce_dirty_spans_fits_within_max_without_crossing_mappings() {
        const P: u64 = 4096;
        // Under limit: unchanged.
        let small = vec![(0x10000, P, 0), (0x12000, P, 2 * P)];
        assert_eq!(coalesce_dirty_spans(small.clone(), 4), small);

        // Two discontiguous host mappings: mapping A at 0x100000 (file_off 0..),
        // mapping B at 0x900000 (file_off 100*P..). Even with max=2 they must
        // never be merged across the mapping gap.
        let spans = vec![
            (0x100000, P, 0),
            (0x100000 + 2 * P, P, 2 * P),
            (0x100000 + 6 * P, P, 6 * P),
            (0x900000, P, 100 * P),
            (0x900000 + 2 * P, P, 102 * P),
        ];
        let merged = coalesce_dirty_spans(spans, 2);
        assert_eq!(
            merged,
            vec![(0x100000, 7 * P, 0), (0x900000, 3 * P, 100 * P)]
        );
    }
}
