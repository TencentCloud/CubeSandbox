// Copyright (c) 2020 Intel Corporation. All rights reserved.
//
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

use super::{register_listener, unregister_listener, vnet_hdr_len, Tap};
use rate_limiter::{BucketReduction, RateLimiter, TokenType};
use std::io;
use std::num::Wrapping;
use std::os::unix::io::{AsRawFd, RawFd};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use thiserror::Error;
use virtio_queue::{Queue, QueueOwnedT, QueueT};
use vm_memory::bitmap::Bitmap;
use vm_memory::{Bytes, GuestAddress, GuestMemory};
use vm_virtio::{AccessPlatform, Translatable};

fn mark_ranges_dirty<B: Bitmap + 'static>(
    mem: &vm_memory::GuestMemoryMmap<B>,
    ranges: &[(GuestAddress, usize)],
    mut written: usize,
) {
    for &(addr, len) in ranges {
        if written == 0 {
            break;
        }
        let n = written.min(len);
        if let Ok(slice) = mem.get_slice(addr, n) {
            slice.bitmap().mark_dirty(0, n);
        }
        written -= n;
    }
}

/// Whether an EIO-drop log line should be emitted after the cumulative dropped
/// count moved from `before` to `after`. Log the first drop, then once per
/// 1000-frame boundary crossed, so a persistently down tap cannot flood the
/// log at line rate. The `tx_dropped_frames` counter is the source of truth
/// for monitoring; this log is best-effort.
fn should_log_dropped(before: u64, after: u64) -> bool {
    (before == 0 && after > 0) || before / 1000 != after / 1000
}

#[derive(Clone)]
pub struct TxVirtio {
    pub counter_bytes: Wrapping<u64>,
    pub counter_frames: Wrapping<u64>,
    pub limit_bytes: Wrapping<u64>,
    pub limit_frames: Wrapping<u64>,
    /// Frames the tap refused with EIO and we dropped instead of killing the
    /// VM (see the EIO branch in `process_desc_chain`).
    pub dropped_frames: Wrapping<u64>,
    /// Malformed frames shorter than the mandatory virtio-net header.
    pub malformed_frames: Wrapping<u64>,
}

impl Default for TxVirtio {
    fn default() -> Self {
        Self::new()
    }
}

impl TxVirtio {
    pub fn new() -> Self {
        TxVirtio {
            counter_bytes: Wrapping(0),
            counter_frames: Wrapping(0),
            limit_bytes: Wrapping(0),
            limit_frames: Wrapping(0),
            dropped_frames: Wrapping(0),
            malformed_frames: Wrapping(0),
        }
    }

    pub fn process_desc_chain<B: Bitmap + 'static>(
        &mut self,
        mem: &vm_memory::GuestMemoryMmap<B>,
        tap: &mut Tap,
        queue: &mut Queue,
        rate_limiter: &mut Option<RateLimiter>,
        access_platform: Option<&Arc<dyn AccessPlatform>>,
        rate_limited: &mut std::sync::Once,
    ) -> Result<bool, NetQueuePairError> {
        let mut retry_write = false;
        let mut rate_limit_reached = BucketReduction::Success;

        while let Some(mut desc_chain) = queue.pop_descriptor_chain(mem) {
            match rate_limit_reached {
                BucketReduction::Failure => {
                    queue.go_to_previous_position();
                    break;
                }
                BucketReduction::OverConsumption(_r) => {
                    break;
                }
                BucketReduction::Success => {}
            }

            let mut next_desc = desc_chain.next();

            let mut iovecs = Vec::new();
            while let Some(desc) = next_desc {
                let desc_addr = desc
                    .addr()
                    .translate_gva(access_platform, desc.len() as usize);
                if !desc.is_write_only() && desc.len() > 0 {
                    let buf = desc_chain
                        .memory()
                        .get_slice(desc_addr, desc.len() as usize)
                        .map_err(NetQueuePairError::GuestMemory)?
                        .ptr_guard_mut();
                    let iovec = libc::iovec {
                        iov_base: buf.as_ptr() as *mut libc::c_void,
                        iov_len: desc.len() as libc::size_t,
                    };
                    iovecs.push(iovec);
                } else {
                    error!(
                        "Invalid descriptor chain: address = 0x{:x} length = {} write_only = {}",
                        desc_addr.0,
                        desc.len(),
                        desc.is_write_only()
                    );
                    return Err(NetQueuePairError::DescriptorChainInvalid);
                }
                next_desc = desc_chain.next();
            }

            let frame_len = iovecs.iter().map(|iovec| iovec.iov_len).sum::<usize>();
            let len = if frame_len < vnet_hdr_len() {
                // The virtio-net header is mandatory. Letting the short chain
                // reach a VNET_HDR tap makes Linux return EINVAL, which is
                // otherwise indistinguishable from a host-side tap failure.
                // Complete it with zero bytes so a malformed guest frame cannot
                // terminate the worker.
                self.malformed_frames += Wrapping(1);
                0
            } else {
                let result = unsafe {
                    libc::writev(
                        tap.as_raw_fd() as libc::c_int,
                        iovecs.as_ptr(),
                        iovecs.len() as libc::c_int,
                    )
                };

                if result < 0 {
                    let e = std::io::Error::last_os_error();

                    /* EAGAIN */
                    if e.kind() == std::io::ErrorKind::WouldBlock {
                        queue.go_to_previous_position();
                        retry_write = true;
                        break;
                    }

                    if e.raw_os_error() != Some(libc::EIO) {
                        error!("net: tx: failed writing to tap: {}", e);
                        return Err(NetQueuePairError::WriteTap(e));
                    }

                    // EIO: the tap refused the frame (device down / carrier
                    // not up). Drop it like real hardware would and keep the
                    // queue alive; see the commit message for the rationale.
                    self.dropped_frames += Wrapping(1);
                    0
                } else {
                    self.counter_bytes += Wrapping(result as u64 - vnet_hdr_len() as u64);
                    self.counter_frames += Wrapping(1);
                    result as u32
                }
            };

            // For the sake of simplicity (similar to the RX rate limiting), we always
            // let the 'last' descriptor chain go-through even if it was over the rate
            // limit, and simply stop processing oncoming `avail_desc` if any.
            if let Some(rate_limiter) = rate_limiter {
                rate_limit_reached = rate_limiter.consume(1, TokenType::Ops);
                if rate_limit_reached != BucketReduction::Success {
                    self.limit_frames += Wrapping(1);
                    rate_limited.call_once(|| info!("net tx ops ratelimit fired"));
                } else {
                    rate_limit_reached = rate_limiter.consume(len as u64, TokenType::Bytes);
                    if rate_limit_reached != BucketReduction::Success {
                        self.limit_bytes += Wrapping(1);
                        rate_limited.call_once(|| info!("net tx bw ratelimit fired"));
                    }
                }
            }

            queue
                .add_used(desc_chain.memory(), desc_chain.head_index(), len)
                .map_err(NetQueuePairError::QueueAddUsed)?;

            if !queue
                .enable_notification(mem)
                .map_err(NetQueuePairError::QueueEnableNotification)?
            {
                break;
            }
        }

        Ok(retry_write)
    }
}

#[derive(Clone)]
pub struct RxVirtio {
    pub counter_bytes: Wrapping<u64>,
    pub counter_frames: Wrapping<u64>,
    pub limit_bytes: Wrapping<u64>,
    pub limit_frames: Wrapping<u64>,
    dirty_ranges: Vec<(GuestAddress, usize)>,
}

impl Default for RxVirtio {
    fn default() -> Self {
        Self::new()
    }
}

impl RxVirtio {
    pub fn new() -> Self {
        RxVirtio {
            counter_bytes: Wrapping(0),
            counter_frames: Wrapping(0),
            limit_bytes: Wrapping(0),
            limit_frames: Wrapping(0),
            dirty_ranges: Vec::new(),
        }
    }

    pub fn process_desc_chain<B: Bitmap + 'static>(
        &mut self,
        mem: &vm_memory::GuestMemoryMmap<B>,
        tap: &mut Tap,
        queue: &mut Queue,
        rate_limiter: &mut Option<RateLimiter>,
        access_platform: Option<&Arc<dyn AccessPlatform>>,
        rate_limited: &mut std::sync::Once,
    ) -> Result<bool, NetQueuePairError> {
        let mut exhausted_descs = true;
        let mut rate_limit_reached = BucketReduction::Success;
        let mut stack_iovecs = [libc::iovec {
            iov_base: std::ptr::null_mut(),
            iov_len: 0,
        }; 8];
        let mut overflow_iovecs = Vec::new();

        while let Some(mut desc_chain) = queue.pop_descriptor_chain(mem) {
            match rate_limit_reached {
                BucketReduction::Failure => {
                    exhausted_descs = false;
                    queue.go_to_previous_position();
                    break;
                }
                BucketReduction::OverConsumption(_r) => {
                    break;
                }
                BucketReduction::Success => {}
            }

            let desc = desc_chain
                .next()
                .ok_or(NetQueuePairError::DescriptorChainTooShort)?;

            let num_buffers_addr = desc_chain
                .memory()
                .checked_offset(
                    desc.addr()
                        .translate_gva(access_platform, desc.len() as usize),
                    10,
                )
                .unwrap();
            let mut next_desc = Some(desc);

            let mut iovec_count = 0usize;
            overflow_iovecs.clear();
            self.dirty_ranges.clear();
            while let Some(desc) = next_desc {
                let desc_addr = desc
                    .addr()
                    .translate_gva(access_platform, desc.len() as usize);
                if desc.is_write_only() && desc.len() > 0 {
                    let len = desc.len() as usize;
                    let buf = mem
                        .get_slice(desc_addr, len)
                        .map_err(NetQueuePairError::GuestMemory)?
                        .ptr_guard_mut();
                    let iovec = libc::iovec {
                        iov_base: buf.as_ptr() as *mut libc::c_void,
                        iov_len: len as libc::size_t,
                    };
                    if overflow_iovecs.is_empty() && iovec_count < stack_iovecs.len() {
                        stack_iovecs[iovec_count] = iovec;
                    } else {
                        if overflow_iovecs.is_empty() {
                            overflow_iovecs.extend_from_slice(&stack_iovecs[..iovec_count]);
                        }
                        overflow_iovecs.push(iovec);
                    }
                    iovec_count += 1;
                    self.dirty_ranges.push((desc_addr, len));
                } else {
                    error!(
                        "Invalid descriptor chain: address = 0x{:x} length = {} write_only = {}",
                        desc_addr.0,
                        desc.len(),
                        desc.is_write_only()
                    );
                    return Err(NetQueuePairError::DescriptorChainInvalid);
                }
                next_desc = desc_chain.next();
            }

            let iovecs = if overflow_iovecs.is_empty() {
                &stack_iovecs[..iovec_count]
            } else {
                &overflow_iovecs[..]
            };
            let len = if !iovecs.is_empty() {
                let result = unsafe {
                    libc::readv(
                        tap.as_raw_fd() as libc::c_int,
                        iovecs.as_ptr(),
                        iovecs.len() as libc::c_int,
                    )
                };
                if result < 0 {
                    let e = std::io::Error::last_os_error();
                    exhausted_descs = false;
                    queue.go_to_previous_position();

                    /* EAGAIN */
                    if e.kind() == std::io::ErrorKind::WouldBlock {
                        break;
                    }

                    error!("net: rx: failed reading from tap: {}", e);
                    return Err(NetQueuePairError::ReadTap(e));
                }

                mark_ranges_dirty(mem, &self.dirty_ranges, result as usize);

                // Write num_buffers to guest memory. We simply write 1 as we
                // never spread the frame over more than one descriptor chain.
                desc_chain
                    .memory()
                    .write_obj(1u16, num_buffers_addr)
                    .map_err(NetQueuePairError::GuestMemory)?;

                self.counter_bytes += Wrapping(result as u64 - vnet_hdr_len() as u64);
                self.counter_frames += Wrapping(1);

                result as u32
            } else {
                0
            };

            // For the sake of simplicity (keeping the handling of RX_QUEUE_EVENT and
            // RX_TAP_EVENT totally asynchronous), we always let the 'last' descriptor
            // chain go-through even if it was over the rate limit, and simply stop
            // processing oncoming `avail_desc` if any.
            if let Some(rate_limiter) = rate_limiter {
                rate_limit_reached = rate_limiter.consume(1, TokenType::Ops);
                if rate_limit_reached != BucketReduction::Success {
                    self.limit_frames += Wrapping(1);
                    rate_limited.call_once(|| info!("net rx ops ratelimit fired"));
                } else {
                    rate_limit_reached = rate_limiter.consume(len as u64, TokenType::Bytes);
                    if rate_limit_reached != BucketReduction::Success {
                        self.limit_bytes += Wrapping(1);
                        rate_limited.call_once(|| info!("net rx bw ratelimit fired"));
                    }
                }
            }

            queue
                .add_used(desc_chain.memory(), desc_chain.head_index(), len)
                .map_err(NetQueuePairError::QueueAddUsed)?;

            if !queue
                .enable_notification(mem)
                .map_err(NetQueuePairError::QueueEnableNotification)?
            {
                break;
            }
        }

        Ok(exhausted_descs)
    }
}

#[derive(Default, Clone)]
pub struct NetCounters {
    pub tx_bytes: Arc<AtomicU64>,
    pub tx_frames: Arc<AtomicU64>,
    pub tx_dropped_frames: Arc<AtomicU64>,
    pub tx_malformed_frames: Arc<AtomicU64>,
    pub rx_bytes: Arc<AtomicU64>,
    pub rx_frames: Arc<AtomicU64>,
    pub rx_limit_bytes: Arc<AtomicU64>,
    pub rx_limit_frames: Arc<AtomicU64>,
    pub tx_limit_bytes: Arc<AtomicU64>,
    pub tx_limit_frames: Arc<AtomicU64>,
}

#[derive(Error, Debug)]
pub enum NetQueuePairError {
    #[error("No memory configured")]
    NoMemoryConfigured,
    #[error("Error registering listener: {0}")]
    RegisterListener(io::Error),
    #[error("Error unregistering listener: {0}")]
    UnregisterListener(io::Error),
    #[error("Error writing to the TAP device: {0}")]
    WriteTap(io::Error),
    #[error("Error reading from the TAP device: {0}")]
    ReadTap(io::Error),
    #[error("Error related to guest memory: {0}")]
    GuestMemory(vm_memory::GuestMemoryError),
    #[error("Returned an error while iterating through the queue: {0}")]
    QueueIteratorFailed(virtio_queue::Error),
    #[error("Descriptor chain is too short")]
    DescriptorChainTooShort,
    #[error("Descriptor chain does not contain valid descriptors")]
    DescriptorChainInvalid,
    #[error("Failed to determine if queue needed notification: {0}")]
    QueueNeedsNotification(virtio_queue::Error),
    #[error("Failed to enable notification on the queue: {0}")]
    QueueEnableNotification(virtio_queue::Error),
    #[error("Failed to add used index to the queue: {0}")]
    QueueAddUsed(virtio_queue::Error),
}

pub struct NetQueuePair {
    pub tap: Tap,
    // With epoll each FD must be unique. So in order to filter the
    // events we need to get a second FD responding to the original
    // device so that we can send EPOLLOUT and EPOLLIN to separate
    // events.
    pub tap_for_write_epoll: Tap,
    pub rx: RxVirtio,
    pub tx: TxVirtio,
    pub epoll_fd: Option<RawFd>,
    pub rx_tap_listening: bool,
    pub tx_tap_listening: bool,
    pub counters: NetCounters,
    pub tap_rx_event_id: u16,
    pub tap_tx_event_id: u16,
    pub rx_desc_avail: bool,
    pub rx_rate_limiter: Option<RateLimiter>,
    pub tx_rate_limiter: Option<RateLimiter>,
    pub access_platform: Option<Arc<dyn AccessPlatform>>,
    pub tx_rate_limited: std::sync::Once,
    pub rx_rate_limited: std::sync::Once,
    pub id: String,
}

impl NetQueuePair {
    pub fn process_tx<B: Bitmap + 'static>(
        &mut self,
        mem: &vm_memory::GuestMemoryMmap<B>,
        queue: &mut Queue,
    ) -> Result<bool, NetQueuePairError> {
        let tx_tap_retry = self.tx.process_desc_chain(
            mem,
            &mut self.tap,
            queue,
            &mut self.tx_rate_limiter,
            self.access_platform.as_ref(),
            &mut self.tx_rate_limited,
        )?;

        // We got told to try again when writing to the tap. Wait for the TAP to be writable
        if tx_tap_retry && !self.tx_tap_listening {
            register_listener(
                self.epoll_fd.unwrap(),
                self.tap_for_write_epoll.as_raw_fd(),
                epoll::Events::EPOLLOUT,
                u64::from(self.tap_tx_event_id),
            )
            .map_err(NetQueuePairError::RegisterListener)?;
            self.tx_tap_listening = true;
            info!("Writing to TAP returned EAGAIN. Listening for TAP to become writable.");
        } else if !tx_tap_retry && self.tx_tap_listening {
            unregister_listener(
                self.epoll_fd.unwrap(),
                self.tap_for_write_epoll.as_raw_fd(),
                epoll::Events::EPOLLOUT,
                u64::from(self.tap_tx_event_id),
            )
            .map_err(NetQueuePairError::UnregisterListener)?;
            self.tx_tap_listening = false;
            info!("Writing to TAP succeeded. No longer listening for TAP to become writable.");
        }

        self.counters
            .tx_bytes
            .fetch_add(self.tx.counter_bytes.0, Ordering::AcqRel);
        self.counters
            .tx_frames
            .fetch_add(self.tx.counter_frames.0, Ordering::AcqRel);
        self.counters
            .tx_malformed_frames
            .fetch_add(self.tx.malformed_frames.0, Ordering::AcqRel);
        self.counters
            .tx_limit_bytes
            .fetch_add(self.tx.limit_bytes.0, Ordering::AcqRel);
        self.counters
            .tx_limit_frames
            .fetch_add(self.tx.limit_frames.0, Ordering::AcqRel);
        if self.tx.dropped_frames.0 != 0 {
            let before = self
                .counters
                .tx_dropped_frames
                .fetch_add(self.tx.dropped_frames.0, Ordering::AcqRel);
            let after = before + self.tx.dropped_frames.0;
            if should_log_dropped(before, after) {
                debug!(
                    "net: tx: tap refused frame(s) with EIO; dropping instead of failing the VM (total dropped: {})",
                    after
                );
            }
        }
        self.tx.counter_bytes = Wrapping(0);
        self.tx.counter_frames = Wrapping(0);
        self.tx.limit_bytes = Wrapping(0);
        self.tx.limit_frames = Wrapping(0);
        self.tx.dropped_frames = Wrapping(0);
        self.tx.malformed_frames = Wrapping(0);

        queue
            .needs_notification(mem)
            .map_err(NetQueuePairError::QueueNeedsNotification)
    }

    pub fn process_rx<B: Bitmap + 'static>(
        &mut self,
        mem: &vm_memory::GuestMemoryMmap<B>,
        queue: &mut Queue,
    ) -> Result<bool, NetQueuePairError> {
        self.rx_desc_avail = !self.rx.process_desc_chain(
            mem,
            &mut self.tap,
            queue,
            &mut self.rx_rate_limiter,
            self.access_platform.as_ref(),
            &mut self.rx_rate_limited,
        )?;
        let rate_limit_reached = self
            .rx_rate_limiter
            .as_ref()
            .map_or(false, |r| r.is_blocked());

        // Stop listening on the `RX_TAP_EVENT` when:
        // 1) there is no available describles, or
        // 2) the RX rate limit is reached.
        if self.rx_tap_listening && (!self.rx_desc_avail || rate_limit_reached) {
            unregister_listener(
                self.epoll_fd.unwrap(),
                self.tap.as_raw_fd(),
                epoll::Events::EPOLLIN,
                u64::from(self.tap_rx_event_id),
            )
            .map_err(NetQueuePairError::UnregisterListener)?;
            self.rx_tap_listening = false;
        }

        self.counters
            .rx_bytes
            .fetch_add(self.rx.counter_bytes.0, Ordering::AcqRel);
        self.counters
            .rx_frames
            .fetch_add(self.rx.counter_frames.0, Ordering::AcqRel);
        self.counters
            .rx_limit_bytes
            .fetch_add(self.rx.limit_bytes.0, Ordering::AcqRel);
        self.counters
            .rx_limit_frames
            .fetch_add(self.rx.limit_frames.0, Ordering::AcqRel);
        self.rx.counter_bytes = Wrapping(0);
        self.rx.counter_frames = Wrapping(0);
        self.rx.limit_bytes = Wrapping(0);
        self.rx.limit_frames = Wrapping(0);

        queue
            .needs_notification(mem)
            .map_err(NetQueuePairError::QueueNeedsNotification)
    }
}

#[cfg(test)]
mod tests {
    use super::{should_log_dropped, NetCounters, RxVirtio, TxVirtio};
    use std::io::Write;
    use std::num::Wrapping;
    use std::os::unix::io::FromRawFd;
    use std::sync::atomic::Ordering;
    use virtio_bindings::bindings::virtio_ring::{VRING_DESC_F_NEXT, VRING_DESC_F_WRITE};
    use vm_memory::bitmap::{AtomicBitmap, Bitmap};
    use vm_memory::{GuestAddress, GuestMemory, GuestMemoryMmap};
    use vm_virtio::queue::testing::VirtQueue as GuestQ;

    #[test]
    fn drops_short_tx_chain_without_writing_to_tap() {
        const QUEUE_ADDRESS: GuestAddress = GuestAddress(0x1_0000);
        const FRAME_ADDRESS: GuestAddress = GuestAddress(0x2_0000);

        let memory = GuestMemoryMmap::from_ranges(&[(GuestAddress(0), 0x3_0000)]).unwrap();
        let guest_queue = GuestQ::new(QUEUE_ADDRESS, &memory, 4);
        guest_queue.dtable[0].set(FRAME_ADDRESS.0, 9, 0, 0);
        guest_queue.avail.ring[0].set(0);
        guest_queue.avail.idx.set(1);
        let mut queue = guest_queue.create_queue();

        // A regular file is deliberately not a TAP. The short-frame check must
        // complete the chain before touching the fd, which also makes this a
        // deterministic fault-injection test without CAP_NET_ADMIN.
        let file = std::fs::File::open("/dev/null").unwrap();
        let mut tap = super::Tap::from_file_for_test(file);
        let mut tx = TxVirtio::new();
        tx.process_desc_chain(
            &memory,
            &mut tap,
            &mut queue,
            &mut None,
            None,
            &mut std::sync::Once::new(),
        )
        .unwrap();

        assert_eq!(guest_queue.used.idx.get(), 1);
        assert_eq!(tx.malformed_frames, Wrapping(1));
        assert_eq!(tx.dropped_frames, Wrapping(0));
    }

    #[test]
    fn malformed_counter_is_independent_from_eio_drops() {
        let counters = NetCounters::default();
        counters.tx_malformed_frames.fetch_add(1, Ordering::Relaxed);

        assert_eq!(counters.tx_malformed_frames.load(Ordering::Relaxed), 1);
        assert_eq!(counters.tx_dropped_frames.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn logs_first_drop() {
        assert!(should_log_dropped(0, 1));
        assert!(should_log_dropped(0, 5));
    }

    #[test]
    fn suppresses_within_the_same_thousand_bucket() {
        assert!(!should_log_dropped(1, 2));
        assert!(!should_log_dropped(500, 999));
        assert!(!should_log_dropped(1000, 1500));
    }

    #[test]
    fn logs_on_each_thousand_boundary_crossed() {
        assert!(should_log_dropped(999, 1000));
        assert!(should_log_dropped(1999, 2001));
        // A single batch spanning several boundaries still logs once.
        assert!(should_log_dropped(1500, 4200));
    }

    #[test]
    fn no_log_when_nothing_was_dropped() {
        assert!(!should_log_dropped(0, 0));
        assert!(!should_log_dropped(42, 42));
    }

    #[test]
    fn rx_marks_dirty_bitmap_across_multi_page_payload() {
        let page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) } as usize;
        let queue_addr = GuestAddress(page_size as u64);
        let buf_base = page_size * 4;
        let mem_size = buf_base + page_size * 4;

        let memory =
            GuestMemoryMmap::<AtomicBitmap>::from_ranges(&[(GuestAddress(0), mem_size)]).unwrap();
        let guest_queue = GuestQ::new(queue_addr, &memory, 4);
        let write_flag = VRING_DESC_F_WRITE as u16;
        let next_flag = VRING_DESC_F_NEXT as u16;
        guest_queue.dtable[0].set(buf_base as u64, page_size as u32, write_flag | next_flag, 1);
        guest_queue.dtable[1].set(
            (buf_base + page_size) as u64,
            (page_size * 2) as u32,
            write_flag,
            0,
        );
        guest_queue.avail.ring[0].set(0);
        guest_queue.avail.idx.set(1);
        let mut queue = guest_queue.create_queue();

        let mut fds = [0i32; 2];
        assert_eq!(
            unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_NONBLOCK) },
            0
        );
        let (rx_file, mut tx_file) = unsafe {
            (
                std::fs::File::from_raw_fd(fds[0]),
                std::fs::File::from_raw_fd(fds[1]),
            )
        };
        let payload = vec![0xABu8; page_size + 512];
        tx_file.write_all(&payload).unwrap();

        let region = memory.find_region(GuestAddress(0)).unwrap();
        region.bitmap().reset();

        let mut tap = super::Tap::from_file_for_test(rx_file);
        let mut rx = RxVirtio::new();
        rx.process_desc_chain(
            &memory,
            &mut tap,
            &mut queue,
            &mut None,
            None,
            &mut std::sync::Once::new(),
        )
        .unwrap();

        assert_eq!(guest_queue.used.idx.get(), 1);
        assert!(region.bitmap().dirty_at(buf_base));
        assert!(region.bitmap().dirty_at(buf_base + page_size));
        assert!(!region.bitmap().dirty_at(buf_base + page_size * 2));
    }
}
