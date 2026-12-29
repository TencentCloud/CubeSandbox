// Copyright 2019 Intel Corporation. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0
//
// Portions Copyright 2018 Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0
//
// Portions Copyright 2017 The Chromium OS Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the THIRD-PARTY file.

/// This is the `VirtioDevice` implementation for our vsock device. It handles the virtio-level
/// device logic: feature negotiation, device configuration, and device activation.
/// The run-time device logic (i.e. event-driven data handling) is implemented by
/// `super::epoll_handler::EpollHandler`.
///
/// We aim to conform to the VirtIO v1.1 spec:
/// https://docs.oasis-open.org/virtio/virtio/v1.1/virtio-v1.1.html
///
/// The vsock device has two input parameters: a CID to identify the device, and a `VsockBackend`
/// to use for offloading vsock traffic.
///
/// Upon its activation, the vsock device creates its `EpollHandler`, passes it the event-interested
/// file descriptors, and registers these descriptors with the VMM `EpollContext`. Going forward,
/// the `EpollHandler` will get notified whenever an event occurs on the just-registered FDs:
/// - an RX queue FD;
/// - a TX queue FD;
/// - an event queue FD; and
/// - a backend FD.
///
use super::{VsockBackend, VsockPacket};
use crate::seccomp_filters::Thread;
use crate::Error as DeviceError;
use crate::GuestMemoryMmap;
use crate::VirtioInterrupt;
use crate::{
    thread_helper::spawn_virtio_thread, ActivateResult, EpollHelper, EpollHelperError,
    EpollHelperHandler, VirtioCommon, VirtioDevice, VirtioDeviceType, VirtioInterruptType,
    EPOLL_HELPER_EVENT_LAST, VIRTIO_F_IN_ORDER, VIRTIO_F_IOMMU_PLATFORM, VIRTIO_F_VERSION_1,
};
use anyhow::anyhow;
use byteorder::{ByteOrder, LittleEndian};
use seccompiler::SeccompAction;
use serde::{Deserialize, Serialize};
use std::io;
use std::ops::Deref;
use std::os::unix::io::{AsRawFd, RawFd};
use std::path::PathBuf;
use std::result;
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, Barrier, RwLock};
use virtio_bindings::bindings::virtio_ring::VIRTIO_RING_F_EVENT_IDX;
use virtio_queue::Queue;
use virtio_queue::QueueOwnedT;
use virtio_queue::QueueT;
use vm_memory::GuestAddressSpace;
use vm_memory::GuestMemoryAtomic;
use vm_migration::{Migratable, MigratableError, Pausable, Snapshot, Snapshottable, Transportable};
use vm_virtio::AccessPlatform;
use vmm_sys_util::eventfd::EventFd;

const QUEUE_SIZE: u16 = 256;
const NUM_QUEUES: usize = 3;
const QUEUE_SIZES: &[u16] = &[QUEUE_SIZE; NUM_QUEUES];

// New descriptors are pending on the rx queue.
pub const RX_QUEUE_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 1;
// New descriptors are pending on the tx queue.
pub const TX_QUEUE_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 2;
// New descriptors are pending on the event queue.
pub const EVT_QUEUE_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 3;
// Notification coming from the backend.
pub const BACKEND_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 4;
// Host sock no-nested event
pub const MUXER_EPOLL_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 20;

/// The `VsockEpollHandler` implements the runtime logic of our vsock device:
/// 1. Respond to TX queue events by wrapping virtio buffers into `VsockPacket`s, then sending those
///    packets to the `VsockBackend`;
/// 2. Forward backend FD event notifications to the `VsockBackend`;
/// 3. Fetch incoming packets from the `VsockBackend` and place them into the virtio RX queue;
/// 4. Whenever we have processed some virtio buffers (either TX or RX), let the driver know by
///    raising our assigned IRQ.
///
/// In a nutshell, the `VsockEpollHandler` logic looks like this:
/// - on TX queue event:
///   - fetch all packets from the TX queue and send them to the backend; then
///   - if the backend has queued up any incoming packets, fetch them into any available RX buffers.
/// - on RX queue event:
///   - fetch any incoming packets, queued up by the backend, into newly available RX buffers.
/// - on backend event:
///   - forward the event to the backend; then
///   - again, attempt to fetch any incoming packets queued by the backend into virtio RX buffers.
///
pub struct VsockEpollHandler<B: VsockBackend> {
    pub mem: GuestMemoryAtomic<GuestMemoryMmap>,
    pub queues: Vec<Queue>,
    pub queue_evts: Vec<EventFd>,
    pub kill_evt: EventFd,
    pub pause_evt: EventFd,
    pub interrupt_cb: Arc<dyn VirtioInterrupt>,
    pub backend: Arc<RwLock<B>>,
    pub access_platform: Option<Arc<dyn AccessPlatform>>,
}

impl<B> VsockEpollHandler<B>
where
    B: VsockBackend,
{
    /// Signal the guest driver that we've used some virtio buffers that it had previously made
    /// available.
    ///
    fn signal_used_queue(&self, queue_index: u16) -> result::Result<(), DeviceError> {
        debug!("vsock: raising IRQ");

        self.interrupt_cb
            .trigger(VirtioInterruptType::Queue(queue_index))
            .map_err(|e| {
                error!("Failed to signal used queue: {:?}", e);
                DeviceError::FailedSignalingUsedQueue(e)
            })
    }

    /// Walk the driver-provided RX queue buffers and attempt to fill them up with any data that we
    /// have pending.
    ///
    fn process_rx(&mut self) -> result::Result<(), DeviceError> {
        debug!("vsock: epoll_handler::process_rx()");

        let mut used_descs = false;

        while let Some(mut desc_chain) = self.queues[0].pop_descriptor_chain(self.mem.memory()) {
            let used_len = match VsockPacket::from_rx_virtq_head(
                &mut desc_chain,
                self.access_platform.as_ref(),
            ) {
                Ok(mut pkt) => {
                    if self.backend.write().unwrap().recv_pkt(&mut pkt).is_ok() {
                        pkt.mark_dirty(desc_chain.memory());
                        pkt.hdr().len() as u32 + pkt.len()
                    } else {
                        // We are using a consuming iterator over the virtio buffers, so, if we can't
                        // fill in this buffer, we'll need to undo the last iterator step.
                        // Notifications are intentionally not re-armed here: the reverted buffer
                        // is already published, so no guest kick could be requested for it. After
                        // a revert this queue is re-driven by backend events (BACKEND_EVENT /
                        // muxer wake-ups -> process_rx()), not by guest kicks.
                        self.queues[0].go_to_previous_position();
                        break;
                    }
                }
                Err(e) => {
                    warn!("vsock: RX queue error: {:?}", e);
                    0
                }
            };

            self.queues[0]
                .add_used(desc_chain.memory(), desc_chain.head_index(), used_len)
                .map_err(DeviceError::QueueAddUsed)?;
            used_descs = true;

            // Re-arm notifications for this queue (publishes avail_event) and stop
            // draining if the driver did not add more buffers while we were re-arming.
            if !self.queues[0]
                .enable_notification(self.mem.memory().deref())
                .map_err(DeviceError::QueueEnableNotification)?
            {
                break;
            }
        }

        if used_descs {
            if self.queues[0]
                .needs_notification(self.mem.memory().deref())
                .map_err(DeviceError::QueueNeedsNotification)?
            {
                self.signal_used_queue(0)?;
            }
        }
        Ok(())
    }

    /// Walk the driver-provided TX queue buffers, package them up as vsock packets, and send them to
    /// the backend for processing.
    ///
    fn process_tx(&mut self) -> result::Result<(), DeviceError> {
        debug!("vsock: epoll_handler::process_tx()");

        let mut used_descs = false;

        while let Some(mut desc_chain) = self.queues[1].pop_descriptor_chain(self.mem.memory()) {
            match VsockPacket::from_tx_virtq_head(&mut desc_chain, self.access_platform.as_ref()) {
                Ok(pkt) => {
                    if self.backend.write().unwrap().send_pkt(&pkt).is_err() {
                        // As in process_rx(), notifications are not re-armed on revert: the
                        // queue is re-driven by backend events (e.g. the connection becoming
                        // writable) rather than by guest kicks.
                        self.queues[1].go_to_previous_position();
                        break;
                    }
                }
                Err(e) => {
                    error!("vsock: error reading TX packet: {:?}", e);
                }
            }

            self.queues[1]
                .add_used(desc_chain.memory(), desc_chain.head_index(), 0)
                .map_err(DeviceError::QueueAddUsed)?;
            used_descs = true;

            // Re-arm notifications for this queue (publishes avail_event) and stop
            // draining if the driver did not add more buffers while we were re-arming.
            if !self.queues[1]
                .enable_notification(self.mem.memory().deref())
                .map_err(DeviceError::QueueEnableNotification)?
            {
                break;
            }
        }

        if used_descs {
            if self.queues[1]
                .needs_notification(self.mem.memory().deref())
                .map_err(DeviceError::QueueNeedsNotification)?
            {
                self.signal_used_queue(1)?;
            }
        }
        Ok(())
    }

    fn run(
        &mut self,
        paused: Arc<AtomicBool>,
        paused_sync: Arc<Barrier>,
    ) -> result::Result<(), EpollHelperError> {
        let mut helper = EpollHelper::new(&self.kill_evt, &self.pause_evt)?;
        helper.add_event(self.queue_evts[0].as_raw_fd(), RX_QUEUE_EVENT)?;
        helper.add_event(self.queue_evts[1].as_raw_fd(), TX_QUEUE_EVENT)?;
        helper.add_event(self.queue_evts[2].as_raw_fd(), EVT_QUEUE_EVENT)?;

        let muxer_epoll_nested = self.backend.read().unwrap().muxer_epoll_nested();
        if muxer_epoll_nested {
            helper.add_event(self.backend.read().unwrap().get_polled_fd(), BACKEND_EVENT)?;
        } else {
            self.backend
                .write()
                .unwrap()
                .set_epoll_helper_fd(helper.as_raw_fd());
            info!(
                "add host sock to eventpoll fd {} to listener...",
                helper.as_raw_fd()
            );
            self.backend.write().unwrap().add_host_sock();
        }

        helper.run(paused, paused_sync, self)?;

        Ok(())
    }
}

impl<B> EpollHelperHandler for VsockEpollHandler<B>
where
    B: VsockBackend,
{
    fn handle_event(
        &mut self,
        _helper: &mut EpollHelper,
        event: &epoll::Event,
    ) -> result::Result<(), EpollHelperError> {
        let evset = match epoll::Events::from_bits(event.events) {
            Some(evset) => evset,
            None => {
                let evbits = event.events;
                warn!("epoll: ignoring unknown event set: 0x{:x}", evbits);
                return Ok(());
            }
        };

        let ev_type = event.data as u16;
        match ev_type {
            RX_QUEUE_EVENT => {
                debug!("vsock: RX queue event");
                self.queue_evts[0].read().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to get RX queue event: {:?}", e))
                })?;
                if self.backend.read().unwrap().has_pending_rx() {
                    self.process_rx().map_err(|e| {
                        EpollHelperError::HandleEvent(anyhow!(
                            "Failed to process RX queue: {:?}",
                            e
                        ))
                    })?;
                }
            }
            TX_QUEUE_EVENT => {
                debug!("vsock: TX queue event");
                self.queue_evts[1].read().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to get TX queue event: {:?}", e))
                })?;

                self.process_tx().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to process TX queue: {:?}", e))
                })?;

                // The backend may have queued up responses to the packets we sent during TX queue
                // processing. If that happened, we need to fetch those responses and place them
                // into RX buffers.
                if self.backend.read().unwrap().has_pending_rx() {
                    self.process_rx().map_err(|e| {
                        EpollHelperError::HandleEvent(anyhow!(
                            "Failed to process RX queue: {:?}",
                            e
                        ))
                    })?;
                }
            }
            EVT_QUEUE_EVENT => {
                debug!("vsock: EVT queue event");
                self.queue_evts[2].read().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to get EVT queue event: {:?}", e))
                })?;
            }
            BACKEND_EVENT => {
                debug!("vsock: backend event");
                self.backend.write().unwrap().notify(evset);
                // After the backend has been kicked, it might've freed up some resources, so we
                // can attempt to send it more data to process.
                // In particular, if `self.backend.send_pkt()` halted the TX queue processing (by
                // returning an error) at some point in the past, now is the time to try walking the
                // TX queue again.
                self.process_tx().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to process TX queue: {:?}", e))
                })?;
                if self.backend.read().unwrap().has_pending_rx() {
                    self.process_rx().map_err(|e| {
                        EpollHelperError::HandleEvent(anyhow!(
                            "Failed to process RX queue: {:?}",
                            e
                        ))
                    })?;
                }
            }
            MUXER_EPOLL_EVENT => {
                debug!("vsock: nested event");
                let fd = (event.data >> 32) as RawFd;
                self.backend
                    .write()
                    .unwrap()
                    .dispatch_muxer_event(fd, evset);

                self.process_tx().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to process TX queue: {:?}", e))
                })?;
                if self.backend.read().unwrap().has_pending_rx() {
                    self.process_rx().map_err(|e| {
                        EpollHelperError::HandleEvent(anyhow!(
                            "Failed to process RX queue: {:?}",
                            e
                        ))
                    })?;
                }
            }
            _ => {
                return Err(EpollHelperError::HandleEvent(anyhow!(
                    "Unknown event for virtio-vsock {}",
                    ev_type
                )));
            }
        }

        Ok(())
    }
}

/// Virtio device exposing virtual socket to the guest.
pub struct Vsock<B: VsockBackend> {
    common: VirtioCommon,
    id: String,
    cid: u64,
    backend: Arc<RwLock<B>>,
    path: PathBuf,
    seccomp_action: SeccompAction,
    exit_evt: EventFd,
}

#[derive(Serialize, Deserialize)]
pub struct VsockState {
    pub avail_features: u64,
    pub acked_features: u64,
    #[serde(default)]
    pub connections: Vec<(u32, u32)>,
}

impl<B> Vsock<B>
where
    B: VsockBackend,
{
    /// Create a new virtio-vsock device with the given VM CID and vsock
    /// backend.
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        id: String,
        cid: u64,
        path: PathBuf,
        mut backend: B,
        iommu: bool,
        seccomp_action: SeccompAction,
        exit_evt: EventFd,
        state: Option<VsockState>,
    ) -> io::Result<Vsock<B>> {
        let (avail_features, acked_features) = if let Some(state) = state {
            debug!("Restoring virtio-vsock {}", id);
            // Instead of letting the guest connection hang/timeout, proactively let
            // the guest know the connection is gone.
            backend.queue_rst_for_connections(state.connections.clone());
            (state.avail_features, state.acked_features)
        } else {
            let mut avail_features = 1u64 << VIRTIO_F_VERSION_1
                | 1u64 << VIRTIO_F_IN_ORDER
                | 1u64 << VIRTIO_RING_F_EVENT_IDX;

            if iommu {
                avail_features |= 1u64 << VIRTIO_F_IOMMU_PLATFORM;
            }
            (avail_features, 0)
        };

        Ok(Vsock {
            common: VirtioCommon {
                device_type: VirtioDeviceType::Vsock as u32,
                avail_features,
                acked_features,
                paused_sync: Some(Arc::new(Barrier::new(2))),
                queue_sizes: QUEUE_SIZES.to_vec(),
                min_queues: NUM_QUEUES as u16,
                ..Default::default()
            },
            id,
            cid,
            backend: Arc::new(RwLock::new(backend)),
            path,
            seccomp_action,
            exit_evt,
        })
    }

    fn state(&self) -> VsockState {
        VsockState {
            avail_features: self.common.avail_features,
            acked_features: self.common.acked_features,
            connections: self.backend.read().unwrap().connections(),
        }
    }
}

impl<B> Drop for Vsock<B>
where
    B: VsockBackend,
{
    fn drop(&mut self) {
        if let Some(kill_evt) = self.common.kill_evt.take() {
            // Ignore the result because there is nothing we can do about it.
            let _ = kill_evt.write(1);
        }
    }
}

impl<B> VirtioDevice for Vsock<B>
where
    B: VsockBackend + Sync + 'static,
{
    fn device_type(&self) -> u32 {
        self.common.device_type
    }

    fn queue_max_sizes(&self) -> &[u16] {
        &self.common.queue_sizes
    }

    fn features(&self) -> u64 {
        self.common.avail_features
    }

    fn ack_features(&mut self, value: u64) {
        self.common.ack_features(value)
    }

    fn read_config(&self, offset: u64, data: &mut [u8]) {
        match offset {
            0 if data.len() == 8 => LittleEndian::write_u64(data, self.cid),
            0 if data.len() == 4 => LittleEndian::write_u32(data, (self.cid & 0xffff_ffff) as u32),
            4 if data.len() == 4 => {
                LittleEndian::write_u32(data, ((self.cid >> 32) & 0xffff_ffff) as u32)
            }
            _ => warn!(
                "vsock: virtio-vsock received invalid read request of {} bytes at offset {}",
                data.len(),
                offset
            ),
        }
    }

    fn activate(
        &mut self,
        mem: GuestMemoryAtomic<GuestMemoryMmap>,
        interrupt_cb: Arc<dyn VirtioInterrupt>,
        queues: Vec<(usize, Queue, EventFd)>,
    ) -> ActivateResult {
        self.common.activate(&queues, &interrupt_cb)?;
        let (kill_evt, pause_evt) = self.common.dup_eventfds();
        let event_idx = self.common.feature_acked(VIRTIO_RING_F_EVENT_IDX.into());

        let mut virtqueues = Vec::new();
        let mut queue_evts = Vec::new();
        for (_, mut queue, queue_evt) in queues {
            // EVENT_IDX is applied uniformly, but only the RX (0) and TX (1) queues are
            // serviced. The event queue (2) is never popped: EVT_QUEUE_EVENT just drains
            // its eventfd, so its avail_event is never published and this is a no-op.
            // Note that avail_event therefore stays 0, so the guest kicks the event queue
            // at most once for the device's lifetime.
            // TODO: if the event queue is ever wired up, it needs the same
            // enable_notification() re-arm and a needs_notification() check before
            // signalling, or its kicks/interrupts will be silently dropped.
            queue.set_event_idx(event_idx);
            virtqueues.push(queue);
            queue_evts.push(queue_evt);
        }

        let mut handler = VsockEpollHandler {
            mem,
            queues: virtqueues,
            queue_evts,
            kill_evt,
            pause_evt,
            interrupt_cb,
            backend: self.backend.clone(),
            access_platform: self.common.access_platform.clone(),
        };

        let paused = self.common.paused.clone();
        let paused_sync = self.common.paused_sync.clone();
        let mut epoll_threads = Vec::new();

        spawn_virtio_thread(
            &self.id,
            &self.seccomp_action,
            Thread::VirtioVsock,
            &mut epoll_threads,
            &self.exit_evt,
            move || handler.run(paused, paused_sync.unwrap()),
        )?;

        self.common.epoll_threads = Some(epoll_threads);

        event!("virtio-device", "activated", "id", &self.id);
        Ok(())
    }

    fn reset(&mut self) -> Option<Arc<dyn VirtioInterrupt>> {
        let result = self.common.reset();
        event!("virtio-device", "reset", "id", &self.id);
        result
    }

    fn shutdown(&mut self) {
        std::fs::remove_file(&self.path).ok();
    }

    fn set_access_platform(&mut self, access_platform: Arc<dyn AccessPlatform>) {
        self.common.set_access_platform(access_platform)
    }
}

impl<B> Pausable for Vsock<B>
where
    B: VsockBackend + Sync + 'static,
{
    fn pause(&mut self) -> result::Result<(), MigratableError> {
        self.common.pause()
    }

    fn resume(&mut self) -> result::Result<(), MigratableError> {
        self.common.resume()
    }
}

impl<B> Snapshottable for Vsock<B>
where
    B: VsockBackend + Sync + 'static,
{
    fn id(&self) -> String {
        self.id.clone()
    }

    fn snapshot(&mut self) -> std::result::Result<Snapshot, MigratableError> {
        let mut snapshot = Snapshot::new_from_state(&self.id, &self.state())?;
        snapshot.add_snapshot(self.backend.write().unwrap().snapshot()?);
        Ok(snapshot)
    }
}
impl<B> Transportable for Vsock<B> where B: VsockBackend + Sync + 'static {}
impl<B> Migratable for Vsock<B> where B: VsockBackend + Sync + 'static {}

#[cfg(test)]
mod tests {
    use super::super::tests::{NoopVirtioInterrupt, TestContext};
    use super::super::*;
    use super::*;
    use crate::vsock::device::{BACKEND_EVENT, EVT_QUEUE_EVENT, RX_QUEUE_EVENT, TX_QUEUE_EVENT};
    use crate::vsock::packet::VSOCK_PKT_HDR_SIZE;
    use crate::ActivateError;
    use libc::EFD_NONBLOCK;
    use virtio_bindings::bindings::virtio_ring::VRING_DESC_F_WRITE;

    #[test]
    fn test_virtio_device() {
        let mut ctx = TestContext::new();
        let avail_features = 1u64 << VIRTIO_F_VERSION_1
            | 1u64 << VIRTIO_F_IN_ORDER
            | 1u64 << VIRTIO_RING_F_EVENT_IDX;
        let device_features = avail_features;
        let driver_features: u64 = avail_features | 1 | (1 << 32);
        let device_pages = [
            (device_features & 0xffff_ffff) as u32,
            (device_features >> 32) as u32,
        ];
        let driver_pages = [
            (driver_features & 0xffff_ffff) as u32,
            (driver_features >> 32) as u32,
        ];
        assert_eq!(ctx.device.device_type(), VirtioDeviceType::Vsock as u32);
        assert_eq!(ctx.device.queue_max_sizes(), QUEUE_SIZES);
        assert_eq!(ctx.device.features() as u32, device_pages[0]);
        assert_eq!((ctx.device.features() >> 32) as u32, device_pages[1]);

        // Ack device features, page 0.
        ctx.device.ack_features(u64::from(driver_pages[0]));
        // Ack device features, page 1.
        ctx.device.ack_features(u64::from(driver_pages[1]) << 32);
        // Check that no side effect are present, and that the acked features are exactly the same
        // as the device features.
        assert_eq!(
            ctx.device.common.acked_features,
            device_features & driver_features
        );

        // Test reading 32-bit chunks.
        let mut data = [0u8; 8];
        ctx.device.read_config(0, &mut data[..4]);
        assert_eq!(
            u64::from(LittleEndian::read_u32(&data)),
            ctx.cid & 0xffff_ffff
        );
        ctx.device.read_config(4, &mut data[4..]);
        assert_eq!(
            u64::from(LittleEndian::read_u32(&data[4..])),
            (ctx.cid >> 32) & 0xffff_ffff
        );

        // Test reading 64-bit.
        let mut data = [0u8; 8];
        ctx.device.read_config(0, &mut data);
        assert_eq!(LittleEndian::read_u64(&data), ctx.cid);

        // Check that out-of-bounds reading doesn't mutate the destination buffer.
        let mut data = [0u8, 1, 2, 3, 4, 5, 6, 7];
        ctx.device.read_config(2, &mut data);
        assert_eq!(data, [0u8, 1, 2, 3, 4, 5, 6, 7]);

        // Just covering lines here, since the vsock device has no writable config.
        // A warning is, however, logged, if the guest driver attempts to write any config data.
        ctx.device.write_config(0, &data[..4]);

        let memory = GuestMemoryAtomic::new(ctx.mem.clone());

        // Test a bad activation.
        let bad_activate =
            ctx.device
                .activate(memory.clone(), Arc::new(NoopVirtioInterrupt {}), Vec::new());
        match bad_activate {
            Err(ActivateError::BadActivate) => (),
            other => panic!("{:?}", other),
        }

        // Test a correct activation.
        ctx.device
            .activate(
                memory,
                Arc::new(NoopVirtioInterrupt {}),
                vec![
                    (
                        0,
                        Queue::new(256).unwrap(),
                        EventFd::new(EFD_NONBLOCK).unwrap(),
                    ),
                    (
                        1,
                        Queue::new(256).unwrap(),
                        EventFd::new(EFD_NONBLOCK).unwrap(),
                    ),
                    (
                        2,
                        Queue::new(256).unwrap(),
                        EventFd::new(EFD_NONBLOCK).unwrap(),
                    ),
                ],
            )
            .unwrap();
    }

    #[test]
    fn test_irq() {
        // Test case: successful IRQ signaling.
        {
            let test_ctx = TestContext::new();
            let ctx = test_ctx.create_epoll_handler_context();

            let _queue: Queue = Queue::new(256).unwrap();
            assert!(ctx.handler.signal_used_queue(0).is_ok());
        }
    }

    #[test]
    fn test_txq_event() {
        // Test case:
        // - the driver has something to send (there's data in the TX queue); and
        // - the backend has no pending RX data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(false);
            ctx.signal_txq_event();

            // The available TX descriptor should have been used.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            // The available RX descriptor should be untouched.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
        }

        // Test case:
        // - the driver has something to send (there's data in the TX queue); and
        // - the backend also has some pending RX data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            ctx.signal_txq_event();

            // Both available RX and TX descriptors should have been used.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
        }

        // Test case:
        // - the driver has something to send (there's data in the TX queue); and
        // - the backend errors out and cannot process the TX queue.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(false);
            ctx.handler
                .backend
                .write()
                .unwrap()
                .set_tx_err(Some(VsockError::NoData));
            ctx.signal_txq_event();

            // Both RX and TX queues should be untouched.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 0);
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
        }

        // Test case:
        // - the driver supplied a malformed TX buffer.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            // Invalidate the packet header descriptor, by setting its length to 0.
            ctx.guest_txvq.dtable[0].len.set(0);
            ctx.signal_txq_event();

            // The available descriptor should have been consumed, but no packet should have
            // reached the backend.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            assert_eq!(ctx.handler.backend.read().unwrap().tx_ok_cnt, 0);
        }

        // Test case: spurious TXQ_EVENT.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            let events = epoll::Events::EPOLLIN;
            let event = epoll::Event::new(events, TX_QUEUE_EVENT as u64);
            let mut epoll_helper =
                EpollHelper::new(&ctx.handler.kill_evt, &ctx.handler.pause_evt).unwrap();

            assert!(
                ctx.handler.handle_event(&mut epoll_helper, &event).is_err(),
                "handle_event() should have failed"
            );
        }
    }

    #[test]
    fn test_txq_event_eventidx() {
        // Test case: same as test_txq_event, but with VIRTIO_RING_F_EVENT_IDX enabled.
        // - the driver has something to send; and
        // - the backend has no pending RX data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(false);
            ctx.signal_txq_event();

            // The available TX descriptor should have been used.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            // The device should have re-armed notifications by publishing avail_event
            // (the index of the next buffer the driver is expected to publish).
            assert_eq!(ctx.guest_txvq.used.event.get(), 1);
            // used_event defaults to 0, so next_used(1) crosses it: one IRQ expected.
            assert_eq!(ctx.irq_count(), 1);
            // The available RX descriptor should be untouched.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
        }

        // Test case: interrupt suppression. The guest sets used_event = 1, i.e. it only
        // wants an IRQ once next_used goes past 1, so consuming one TX buffer must not
        // raise an interrupt.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(false);
            ctx.guest_txvq.avail.event.set(1);
            ctx.signal_txq_event();

            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            assert_eq!(ctx.irq_count(), 0);
        }

        // Test case: batch drain. Two TX chains are available, so enable_notification()
        // returns true after the first one and a single kick must drain the whole batch
        // with exactly one IRQ.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(false);
            // Re-shape the queue into two header-only (zero-length) chains.
            ctx.guest_txvq.dtable[0].set(0x0050_0000, VSOCK_PKT_HDR_SIZE as u32, 0, 0);
            ctx.guest_txvq.dtable[1].set(0x0050_1000, VSOCK_PKT_HDR_SIZE as u32, 0, 0);
            ctx.guest_txvq.avail.ring[0].set(0);
            ctx.guest_txvq.avail.ring[1].set(1);
            ctx.guest_txvq.avail.idx.set(2);
            ctx.signal_txq_event();

            assert_eq!(ctx.guest_txvq.used.idx.get(), 2);
            assert_eq!(ctx.handler.backend.read().unwrap().tx_ok_cnt, 2);
            assert_eq!(ctx.guest_txvq.used.event.get(), 2);
            assert_eq!(ctx.irq_count(), 1);
        }

        // Test case:
        // - the driver has something to send; and
        // - the backend also has some pending RX data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            ctx.signal_txq_event();

            // Both available RX and TX descriptors should have been used.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
        }
    }

    #[test]
    fn test_rxq_event_eventidx() {
        // Test case: with VIRTIO_RING_F_EVENT_IDX enabled, the backend has pending RX data
        // that can be forwarded to the driver.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            ctx.signal_rxq_event();

            // The available RX descriptor should have been used.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
            // The device should have re-armed notifications by publishing avail_event.
            assert_eq!(ctx.guest_rxvq.used.event.get(), 1);
            // used_event defaults to 0, so next_used(1) crosses it: one IRQ expected.
            assert_eq!(ctx.irq_count(), 1);
            // The available TX descriptor should be untouched.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 0);
        }

        // Test case: interrupt suppression. With used_event = 1 the guest asked not to be
        // interrupted for the first used buffer, so no IRQ must be raised.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            ctx.guest_rxvq.avail.event.set(1);
            ctx.signal_rxq_event();

            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
            assert_eq!(ctx.irq_count(), 0);
        }

        // Test case: batch drain. Two RX chains are available, so a single kick must fill
        // both of them with exactly one IRQ.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            // Re-shape the queue into two single-descriptor chains (Linux >= v6.3 layout).
            let len = (VSOCK_PKT_HDR_SIZE + 4096) as u32;
            let flags = VRING_DESC_F_WRITE.try_into().unwrap();
            ctx.guest_rxvq.dtable[0].set(0x0040_0000, len, flags, 0);
            ctx.guest_rxvq.dtable[1].set(0x0040_2000, len, flags, 0);
            ctx.guest_rxvq.avail.ring[0].set(0);
            ctx.guest_rxvq.avail.ring[1].set(1);
            ctx.guest_rxvq.avail.idx.set(2);
            ctx.signal_rxq_event();

            assert_eq!(ctx.guest_rxvq.used.idx.get(), 2);
            assert_eq!(ctx.handler.backend.read().unwrap().rx_ok_cnt, 2);
            assert_eq!(ctx.guest_rxvq.used.event.get(), 2);
            assert_eq!(ctx.irq_count(), 1);
        }
    }

    #[test]
    fn test_rxq_revert_eventidx() {
        // Test case: the backend fails to fill the RX buffer, so the chain is reverted.
        // Nothing is used, no IRQ is raised and avail_event is not advanced; a later
        // backend event must then drive the RX queue again.
        let test_ctx = TestContext::new();
        let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

        // Keep the TX queue empty so that only RX contributes to the IRQ count.
        ctx.guest_txvq.avail.idx.set(0);
        ctx.handler.backend.write().unwrap().set_pending_rx(true);
        ctx.handler
            .backend
            .write()
            .unwrap()
            .set_rx_err(Some(VsockError::NoData));
        ctx.signal_rxq_event();

        assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
        assert_eq!(ctx.guest_rxvq.used.event.get(), 0);
        assert_eq!(ctx.irq_count(), 0);

        ctx.signal_backend_event();

        assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
        assert_eq!(ctx.guest_rxvq.used.event.get(), 1);
        assert_eq!(ctx.handler.backend.read().unwrap().rx_ok_cnt, 1);
        assert_eq!(ctx.irq_count(), 1);
    }

    #[test]
    fn test_txq_revert_eventidx() {
        // Test case: the backend refuses the TX packet, so the chain is reverted. Nothing
        // is used, no IRQ is raised and avail_event is not advanced; a later backend event
        // (e.g. the connection becoming writable) must then drive the TX queue again.
        let test_ctx = TestContext::new();
        let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

        ctx.handler.backend.write().unwrap().set_pending_rx(false);
        ctx.handler
            .backend
            .write()
            .unwrap()
            .set_tx_err(Some(VsockError::NoData));
        ctx.signal_txq_event();

        assert_eq!(ctx.guest_txvq.used.idx.get(), 0);
        assert_eq!(ctx.guest_txvq.used.event.get(), 0);
        assert_eq!(ctx.irq_count(), 0);

        ctx.signal_backend_event();

        assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
        assert_eq!(ctx.guest_txvq.used.event.get(), 1);
        assert_eq!(ctx.handler.backend.read().unwrap().tx_ok_cnt, 1);
        assert_eq!(ctx.irq_count(), 1);
        assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
    }

    #[test]
    fn test_txq_malformed_eventidx() {
        // Test case: a malformed TX chain is still returned to the driver, re-arms
        // notifications and raises an IRQ, without reaching the backend.
        let test_ctx = TestContext::new();
        let mut ctx = test_ctx.create_epoll_handler_context_eventidx();

        ctx.handler.backend.write().unwrap().set_pending_rx(false);
        // Invalidate the packet header descriptor, by setting its length to 0.
        ctx.guest_txvq.dtable[0].len.set(0);
        ctx.signal_txq_event();

        assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
        assert_eq!(ctx.handler.backend.read().unwrap().tx_ok_cnt, 0);
        assert_eq!(ctx.guest_txvq.used.event.get(), 1);
        assert_eq!(ctx.irq_count(), 1);
    }

    #[test]
    fn test_rxq_event() {
        // Test case:
        // - there is pending RX data in the backend; and
        // - the driver makes RX buffers available; and
        // - the backend successfully places its RX data into the queue.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            ctx.handler
                .backend
                .write()
                .unwrap()
                .set_rx_err(Some(VsockError::NoData));
            ctx.signal_rxq_event();

            // The available RX buffer should've been left untouched.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
        }

        // Test case:
        // - there is pending RX data in the backend; and
        // - the driver makes RX buffers available; and
        // - the backend errors out, when attempting to receive data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);
            ctx.signal_rxq_event();

            // The available RX buffer should have been used.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
        }

        // Test case: the driver provided a malformed RX descriptor chain.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            // Invalidate the packet header descriptor, by setting its length to 0.
            ctx.guest_rxvq.dtable[0].len.set(0);

            // The chain should've been processed, without employing the backend.
            assert!(ctx.handler.process_rx().is_ok());
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
            assert_eq!(ctx.handler.backend.read().unwrap().rx_ok_cnt, 0);
        }

        // Test case: spurious RXQ_EVENT.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();
            ctx.handler.backend.write().unwrap().set_pending_rx(false);

            let events = epoll::Events::EPOLLIN;
            let event = epoll::Event::new(events, RX_QUEUE_EVENT as u64);
            let mut epoll_helper =
                EpollHelper::new(&ctx.handler.kill_evt, &ctx.handler.pause_evt).unwrap();

            assert!(
                ctx.handler.handle_event(&mut epoll_helper, &event).is_err(),
                "handle_event() should have failed"
            );
        }
    }

    #[test]
    fn test_evq_event() {
        // Test case: spurious EVQ_EVENT.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();
            ctx.handler.backend.write().unwrap().set_pending_rx(false);

            let events = epoll::Events::EPOLLIN;
            let event = epoll::Event::new(events, EVT_QUEUE_EVENT as u64);
            let mut epoll_helper =
                EpollHelper::new(&ctx.handler.kill_evt, &ctx.handler.pause_evt).unwrap();

            assert!(
                ctx.handler.handle_event(&mut epoll_helper, &event).is_err(),
                "handle_event() should have failed"
            );
        }
    }

    #[test]
    fn test_backend_event() {
        // Test case:
        // - a backend event is received; and
        // - the backend has pending RX data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(true);

            let events = epoll::Events::EPOLLIN;
            let event = epoll::Event::new(events, BACKEND_EVENT as u64);
            let mut epoll_helper =
                EpollHelper::new(&ctx.handler.kill_evt, &ctx.handler.pause_evt).unwrap();
            assert!(ctx.handler.handle_event(&mut epoll_helper, &event).is_ok());

            // The backend should've received this event.
            assert_eq!(
                ctx.handler.backend.read().unwrap().evset,
                Some(epoll::Events::EPOLLIN)
            );
            // TX queue processing should've been triggered.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            // RX queue processing should've been triggered.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
        }

        // Test case:
        // - a backend event is received; and
        // - the backend doesn't have any pending RX data.
        {
            let test_ctx = TestContext::new();
            let mut ctx = test_ctx.create_epoll_handler_context();

            ctx.handler.backend.write().unwrap().set_pending_rx(false);

            let events = epoll::Events::EPOLLIN;
            let event = epoll::Event::new(events, BACKEND_EVENT as u64);
            let mut epoll_helper =
                EpollHelper::new(&ctx.handler.kill_evt, &ctx.handler.pause_evt).unwrap();
            assert!(ctx.handler.handle_event(&mut epoll_helper, &event).is_ok());

            // The backend should've received this event.
            assert_eq!(
                ctx.handler.backend.read().unwrap().evset,
                Some(epoll::Events::EPOLLIN)
            );
            // TX queue processing should've been triggered.
            assert_eq!(ctx.guest_txvq.used.idx.get(), 1);
            // The RX queue should've been left untouched.
            assert_eq!(ctx.guest_rxvq.used.idx.get(), 0);
        }
    }

    #[test]
    fn test_unknown_event() {
        let test_ctx = TestContext::new();
        let mut ctx = test_ctx.create_epoll_handler_context();

        let events = epoll::Events::EPOLLIN;
        let event = epoll::Event::new(events, 0xff);
        let mut epoll_helper =
            EpollHelper::new(&ctx.handler.kill_evt, &ctx.handler.pause_evt).unwrap();

        assert!(
            ctx.handler.handle_event(&mut epoll_helper, &event).is_err(),
            "handle_event() should have failed"
        );
    }

    #[test]
    fn test_rx_marks_dirty_bitmap() {
        use crate::vsock::packet::VSOCK_PKT_HDR_SIZE;
        use virtio_bindings::bindings::virtio_ring::{VRING_DESC_F_NEXT, VRING_DESC_F_WRITE};
        use vm_memory::bitmap::Bitmap;
        use vm_memory::{Bytes, GuestAddress, GuestMemory};

        let page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) } as usize;
        let hdr_gpa = 0x0040_0000usize;
        let buf_gpa = hdr_gpa + page_size;
        let payload_len = (page_size + 64) as u32;

        let test_ctx = TestContext::new();
        let mut ctx = test_ctx.create_epoll_handler_context();
        ctx.guest_rxvq.dtable[0].set(
            hdr_gpa as u64,
            VSOCK_PKT_HDR_SIZE as u32,
            (VRING_DESC_F_WRITE | VRING_DESC_F_NEXT) as u16,
            1,
        );
        ctx.guest_rxvq.dtable[1].set(
            buf_gpa as u64,
            (page_size * 3) as u32,
            VRING_DESC_F_WRITE as u16,
            0,
        );
        // Header len field sits at byte offset 24; TestBackend::recv_pkt keeps it intact.
        test_ctx
            .mem
            .write_obj(payload_len.to_le(), GuestAddress((hdr_gpa + 24) as u64))
            .unwrap();

        let region = test_ctx.mem.find_region(GuestAddress(0)).unwrap();
        region.bitmap().reset();

        ctx.handler.backend.write().unwrap().set_pending_rx(true);
        ctx.signal_rxq_event();

        assert_eq!(ctx.guest_rxvq.used.idx.get(), 1);
        assert!(region.bitmap().dirty_at(hdr_gpa));
        assert!(region.bitmap().dirty_at(buf_gpa));
        assert!(region.bitmap().dirty_at(buf_gpa + page_size));
        assert!(!region.bitmap().dirty_at(buf_gpa + page_size * 2));
    }
}
