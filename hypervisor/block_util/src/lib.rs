// Copyright 2018 Amazon.com, Inc. or its affiliates. All Rights Reserved.
//
// Portions Copyright 2017 The Chromium OS Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE-BSD-3-Clause file.
//
// Copyright © 2020 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

#[macro_use]
extern crate log;

pub mod async_io;
pub mod fixed_vhd_async;
pub mod fixed_vhd_sync;
pub mod qcow_sync;
pub mod raw_async;
pub mod raw_sync;
pub mod vhd;
pub mod vhdx_sync;

use crate::async_io::{AsyncIo, AsyncIoError, AsyncIoResult};
use io_uring::{opcode, IoUring, Probe};
use serde::{Deserialize, Serialize};
use std::alloc::{alloc_zeroed, dealloc, Layout};
use std::cmp;
use std::convert::TryInto;
use std::fs::File;
use std::io::{self, IoSlice, IoSliceMut, Read, Seek, SeekFrom, Write};
use std::os::linux::fs::MetadataExt;
use std::path::Path;
use std::result;
use std::sync::Arc;
use std::sync::MutexGuard;
use thiserror::Error;
use virtio_bindings::bindings::virtio_blk::*;
use virtio_queue::DescriptorChain;
use vm_memory::{
    bitmap::Bitmap, ByteValued, Bytes, GuestAddress, GuestMemory, GuestMemoryError,
    GuestMemoryLoadGuard,
};
use vm_virtio::{AccessPlatform, Translatable};
use vmm_sys_util::eventfd::EventFd;

const SECTOR_SHIFT: u8 = 9;
pub const SECTOR_SIZE: u64 = 0x01 << SECTOR_SHIFT;

#[derive(Error, Debug)]
pub enum Error {
    #[error("Guest gave us bad memory addresses")]
    GuestMemory(GuestMemoryError),
    #[error("Guest gave us offsets that would have overflowed a usize")]
    CheckedOffset(GuestAddress, usize),
    #[error("Guest gave us a write only descriptor that protocol says to read from")]
    UnexpectedWriteOnlyDescriptor,
    #[error("Guest gave us a read only descriptor that protocol says to write to")]
    UnexpectedReadOnlyDescriptor,
    #[error("Guest gave us too few descriptors in a descriptor chain")]
    DescriptorChainTooShort,
    #[error("Guest gave us a descriptor that was too short to use")]
    DescriptorLengthTooSmall,
    #[error("Getting a block's metadata fails for any reason")]
    GetFileMetadata,
    #[error("The requested operation would cause a seek beyond disk end")]
    InvalidOffset,
    #[error("The requested operation does not support multiple descriptors")]
    TooManyDescriptors,
}

fn build_device_id(disk_path: &Path) -> result::Result<String, Error> {
    let blk_metadata = match disk_path.metadata() {
        Err(_) => return Err(Error::GetFileMetadata),
        Ok(m) => m,
    };
    // This is how kvmtool does it.
    let device_id = format!(
        "{}{}{}",
        blk_metadata.st_dev(),
        blk_metadata.st_rdev(),
        blk_metadata.st_ino()
    );
    Ok(device_id)
}

pub fn build_disk_image_id(disk_path: &Path) -> Vec<u8> {
    let mut default_disk_image_id = vec![0; VIRTIO_BLK_ID_BYTES as usize];
    match build_device_id(disk_path) {
        Err(_) => {
            warn!("Could not generate device id. We'll use a default.");
        }
        Ok(m) => {
            // The kernel only knows to read a maximum of VIRTIO_BLK_ID_BYTES.
            // This will also zero out any leftover bytes.
            let disk_id = m.as_bytes();
            let bytes_to_copy = cmp::min(disk_id.len(), VIRTIO_BLK_ID_BYTES as usize);
            default_disk_image_id[..bytes_to_copy].clone_from_slice(&disk_id[..bytes_to_copy])
        }
    }
    default_disk_image_id
}

#[derive(Error, Debug)]
pub enum ExecuteError {
    #[error("Bad request: {0}")]
    BadRequest(Error),
    #[error("Falied to flush: {0}")]
    Flush(io::Error),
    #[error("Failed to read: {0}")]
    Read(GuestMemoryError),
    #[error("Failed to read_exact: {0}")]
    ReadExact(io::Error),
    #[error("Failed to seek: {0}")]
    Seek(io::Error),
    #[error("Failed to write: {0}")]
    Write(GuestMemoryError),
    #[error("Failed to write_all: {0}")]
    WriteAll(io::Error),
    #[error("Unsupported request: {0}")]
    Unsupported(u32),
    #[error("Failed to submit io uring: {0}")]
    SubmitIoUring(io::Error),
    #[error("Failed to get guest address: {0}")]
    GetHostAddress(GuestMemoryError),
    #[error("Failed to async read: {0}")]
    AsyncRead(AsyncIoError),
    #[error("Failed to async write: {0}")]
    AsyncWrite(AsyncIoError),
    #[error("failed to async flush: {0}")]
    AsyncFlush(AsyncIoError),
    #[error("Failed allocating a temporary buffer: {0}")]
    TemporaryBufferAllocation(io::Error),
}

impl ExecuteError {
    pub fn status(&self) -> u32 {
        match *self {
            ExecuteError::BadRequest(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::Flush(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::Read(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::ReadExact(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::Seek(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::Write(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::WriteAll(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::Unsupported(_) => VIRTIO_BLK_S_UNSUPP,
            ExecuteError::SubmitIoUring(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::GetHostAddress(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::AsyncRead(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::AsyncWrite(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::AsyncFlush(_) => VIRTIO_BLK_S_IOERR,
            ExecuteError::TemporaryBufferAllocation(_) => VIRTIO_BLK_S_IOERR,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RequestType {
    In,
    Out,
    Flush,
    GetDeviceId,
    Unsupported(u32),
}

pub fn request_type<B: Bitmap + 'static>(
    mem: &vm_memory::GuestMemoryMmap<B>,
    desc_addr: GuestAddress,
) -> result::Result<RequestType, Error> {
    let type_ = mem.read_obj(desc_addr).map_err(Error::GuestMemory)?;
    match type_ {
        VIRTIO_BLK_T_IN => Ok(RequestType::In),
        VIRTIO_BLK_T_OUT => Ok(RequestType::Out),
        VIRTIO_BLK_T_FLUSH => Ok(RequestType::Flush),
        VIRTIO_BLK_T_GET_ID => Ok(RequestType::GetDeviceId),
        t => Ok(RequestType::Unsupported(t)),
    }
}

fn sector<B: Bitmap + 'static>(
    mem: &vm_memory::GuestMemoryMmap<B>,
    desc_addr: GuestAddress,
) -> result::Result<u64, Error> {
    const SECTOR_OFFSET: usize = 8;
    let addr = match mem.checked_offset(desc_addr, SECTOR_OFFSET) {
        Some(v) => v,
        None => return Err(Error::CheckedOffset(desc_addr, SECTOR_OFFSET)),
    };

    mem.read_obj(addr).map_err(Error::GuestMemory)
}

#[derive(Debug)]
pub struct AlignedOperation {
    origin_ptr: u64,
    aligned_ptr: u64,
    size: usize,
    data_offset: usize,
    // Only the first fragment of a shared bounce buffer owns the allocation.
    layout: Option<Layout>,
}

#[derive(Debug)]
pub struct Request {
    pub request_type: RequestType,
    pub sector: u64,
    pub data_descriptors: Vec<(GuestAddress, u32)>,
    pub status_addr: GuestAddress,
    pub writeback: bool,
    pub aligned_operations: Vec<AlignedOperation>,
}

impl Request {
    pub fn parse<B: Bitmap + 'static>(
        desc_chain: &mut DescriptorChain<GuestMemoryLoadGuard<vm_memory::GuestMemoryMmap<B>>>,
        access_platform: Option<&Arc<dyn AccessPlatform>>,
    ) -> result::Result<Request, Error> {
        let hdr_desc = desc_chain
            .next()
            .ok_or(Error::DescriptorChainTooShort)
            .map_err(|e| {
                error!("Missing head descriptor");
                e
            })?;

        // The head contains the request type which MUST be readable.
        if hdr_desc.is_write_only() {
            return Err(Error::UnexpectedWriteOnlyDescriptor);
        }

        let hdr_desc_addr = hdr_desc
            .addr()
            .translate_gva(access_platform, hdr_desc.len() as usize);

        let mut req = Request {
            request_type: request_type(desc_chain.memory(), hdr_desc_addr)?,
            sector: sector(desc_chain.memory(), hdr_desc_addr)?,
            data_descriptors: Vec::new(),
            status_addr: GuestAddress(0),
            writeback: true,
            aligned_operations: Vec::new(),
        };

        let status_desc;
        let mut desc = desc_chain
            .next()
            .ok_or(Error::DescriptorChainTooShort)
            .map_err(|e| {
                error!("Only head descriptor present: request = {:?}", req);
                e
            })?;

        if !desc.has_next() {
            status_desc = desc;
            // Only flush requests are allowed to skip the data descriptor.
            if req.request_type != RequestType::Flush {
                error!("Need a data descriptor: request = {:?}", req);
                return Err(Error::DescriptorChainTooShort);
            }
        } else {
            while desc.has_next() {
                if desc.is_write_only() && req.request_type == RequestType::Out {
                    return Err(Error::UnexpectedWriteOnlyDescriptor);
                }
                if !desc.is_write_only() && req.request_type == RequestType::In {
                    return Err(Error::UnexpectedReadOnlyDescriptor);
                }
                if !desc.is_write_only() && req.request_type == RequestType::GetDeviceId {
                    return Err(Error::UnexpectedReadOnlyDescriptor);
                }

                req.data_descriptors.push((
                    desc.addr()
                        .translate_gva(access_platform, desc.len() as usize),
                    desc.len(),
                ));
                desc = desc_chain
                    .next()
                    .ok_or(Error::DescriptorChainTooShort)
                    .map_err(|e| {
                        error!("DescriptorChain corrupted: request = {:?}", req);
                        e
                    })?;
            }
            status_desc = desc;
        }

        // The status MUST always be writable.
        if !status_desc.is_write_only() {
            return Err(Error::UnexpectedReadOnlyDescriptor);
        }

        if status_desc.len() < 1 {
            return Err(Error::DescriptorLengthTooSmall);
        }

        req.status_addr = status_desc
            .addr()
            .translate_gva(access_platform, status_desc.len() as usize);

        Ok(req)
    }

    pub fn execute<T: Seek + Read + Write, B: Bitmap + 'static>(
        &self,
        disk: &mut T,
        disk_nsectors: u64,
        mem: &vm_memory::GuestMemoryMmap<B>,
        disk_id: &[u8],
    ) -> result::Result<u32, ExecuteError> {
        disk.seek(SeekFrom::Start(self.sector << SECTOR_SHIFT))
            .map_err(ExecuteError::Seek)?;
        let mut len = 0;
        for (data_addr, data_len) in &self.data_descriptors {
            let mut top: u64 = u64::from(*data_len) / SECTOR_SIZE;
            if u64::from(*data_len) % SECTOR_SIZE != 0 {
                top += 1;
            }
            top = top
                .checked_add(self.sector)
                .ok_or(ExecuteError::BadRequest(Error::InvalidOffset))?;
            if top > disk_nsectors {
                return Err(ExecuteError::BadRequest(Error::InvalidOffset));
            }

            match self.request_type {
                RequestType::In => {
                    let mut buf = vec![0u8; *data_len as usize];
                    disk.read_exact(&mut buf).map_err(ExecuteError::ReadExact)?;
                    mem.read_exact_volatile_from(
                        *data_addr,
                        &mut buf.as_slice(),
                        *data_len as usize,
                    )
                    .map_err(ExecuteError::Read)?;
                    len += data_len;
                }
                RequestType::Out => {
                    let mut buf: Vec<u8> = Vec::new();
                    mem.write_volatile_to(*data_addr, &mut buf, *data_len as usize)
                        .map_err(ExecuteError::Write)?;
                    disk.write_all(&buf).map_err(ExecuteError::WriteAll)?;
                    if !self.writeback {
                        disk.flush().map_err(ExecuteError::Flush)?;
                    }
                }
                RequestType::Flush => disk.flush().map_err(ExecuteError::Flush)?,
                RequestType::GetDeviceId => {
                    if (*data_len as usize) < disk_id.len() {
                        return Err(ExecuteError::BadRequest(Error::InvalidOffset));
                    }
                    mem.write_slice(disk_id, *data_addr)
                        .map_err(ExecuteError::Write)?;
                }
                RequestType::Unsupported(t) => return Err(ExecuteError::Unsupported(t)),
            };
        }
        Ok(len)
    }

    pub fn execute_async<B: Bitmap + 'static>(
        &mut self,
        mem: &vm_memory::GuestMemoryMmap<B>,
        disk_nsectors: u64,
        disk_image: &mut dyn AsyncIo,
        disk_id: &[u8],
        user_data: u64,
    ) -> result::Result<bool, ExecuteError> {
        let sector = self.sector;
        let request_type = self.request_type;
        let offset = (sector << SECTOR_SHIFT) as libc::off_t;

        let mut iovecs = Vec::new();
        let mut data_offset = 0usize;
        struct SplitBuffer {
            len: usize,
            used: usize,
            base: *mut u8,
        }
        let mut packed = None;
        let mut checked_split = false;
        for (idx, (data_addr, data_len)) in self.data_descriptors.iter().enumerate() {
            if *data_len == 0 {
                continue;
            }
            let mut top: u64 = u64::from(*data_len) / SECTOR_SIZE;
            if u64::from(*data_len) % SECTOR_SIZE != 0 {
                top += 1;
            }
            top = top
                .checked_add(sector)
                .ok_or(ExecuteError::BadRequest(Error::InvalidOffset))?;
            if top > disk_nsectors {
                return Err(ExecuteError::BadRequest(Error::InvalidOffset));
            }

            let origin_ptr = mem
                .get_slice(*data_addr, *data_len as usize)
                .map_err(ExecuteError::GetHostAddress)?
                .ptr_guard();

            // RAW direct I/O also needs aligned lengths. Pack fragments only
            // through the next descriptor ending on a sector boundary.
            if packed.is_none()
                && u64::from(*data_len) % SECTOR_SIZE != 0
                && matches!(request_type, RequestType::In | RequestType::Out)
                && disk_image.requires_aligned_segments()
            {
                if !checked_split {
                    // Include whole sectors after the split as well as the prefix.
                    let total: u64 = self
                        .data_descriptors
                        .iter()
                        .map(|&(_, n)| u64::from(n))
                        .sum();
                    if total % SECTOR_SIZE != 0
                        || total > i32::MAX as u64
                        || total / SECTOR_SIZE > disk_nsectors - sector
                    {
                        return Err(ExecuteError::BadRequest(Error::InvalidOffset));
                    }
                    checked_split = true;
                }
                let mut bytes = 0usize;
                for &(addr, len) in &self.data_descriptors[idx..] {
                    if len == 0 {
                        continue;
                    }
                    mem.get_slice(addr, len as usize)
                        .map_err(ExecuteError::GetHostAddress)?;
                    bytes += len as usize;
                    if bytes % SECTOR_SIZE as usize == 0 {
                        break;
                    }
                }
                packed = Some(SplitBuffer {
                    len: bytes,
                    used: 0,
                    base: std::ptr::null_mut(),
                });
            }
            let iov_base = if packed.is_some() || (origin_ptr.as_ptr() as u64) % SECTOR_SIZE != 0 {
                let bytes = packed.as_ref().map_or(*data_len as usize, |buf| buf.len);
                let (aligned_ptr, layout) =
                    if let Some(buf) = packed.as_ref().filter(|buf| buf.used != 0) {
                        // SAFETY: this fragment is inside the previously allocated group.
                        (unsafe { buf.base.add(buf.used) }, None)
                    } else {
                        let layout = Layout::from_size_align(bytes, SECTOR_SIZE as usize).unwrap();
                        // SAFETY: the length is nonzero and the owner is recorded below.
                        let ptr = unsafe { alloc_zeroed(layout) };
                        if ptr.is_null() {
                            return Err(ExecuteError::TemporaryBufferAllocation(
                                io::Error::last_os_error(),
                            ));
                        }
                        (ptr, Some(layout))
                    };

                // We need to perform the copy beforehand in case we're writing
                // data out.
                if request_type == RequestType::Out {
                    // Safe because destination buffer has been allocated with
                    // the proper size.
                    unsafe { std::ptr::copy(origin_ptr.as_ptr(), aligned_ptr, *data_len as usize) };
                }

                // Store both origin and aligned pointers for complete_async()
                // to process them.
                self.aligned_operations.push(AlignedOperation {
                    origin_ptr: origin_ptr.as_ptr() as u64,
                    aligned_ptr: aligned_ptr as u64,
                    size: *data_len as usize,
                    data_offset,
                    layout,
                });

                if let Some(buf) = &mut packed {
                    if buf.used == 0 {
                        buf.base = aligned_ptr;
                        iovecs.push(libc::iovec {
                            iov_base: aligned_ptr.cast(),
                            iov_len: buf.len,
                        });
                    }
                    buf.used += *data_len as usize;
                    data_offset += *data_len as usize;
                    if buf.used == buf.len {
                        packed = None;
                    }
                    continue;
                }
                aligned_ptr as *mut libc::c_void
            } else {
                origin_ptr.as_ptr() as *mut libc::c_void
            };

            let iovec = libc::iovec {
                iov_base,
                iov_len: *data_len as libc::size_t,
            };
            iovecs.push(iovec);
            data_offset = data_offset.saturating_add(*data_len as usize);
        }

        // Queue operations expected to be submitted.
        match request_type {
            RequestType::In => {
                for (data_addr, data_len) in &self.data_descriptors {
                    mem.get_slice(*data_addr, *data_len as usize)
                        .map_err(ExecuteError::GetHostAddress)?
                        .bitmap()
                        .mark_dirty(0, *data_len as usize);
                }
                disk_image
                    .read_vectored(offset, iovecs, user_data)
                    .map_err(ExecuteError::AsyncRead)?;
            }
            RequestType::Out => {
                disk_image
                    .write_vectored(offset, iovecs, user_data)
                    .map_err(ExecuteError::AsyncWrite)?;
            }
            RequestType::Flush => {
                disk_image
                    .fsync(Some(user_data))
                    .map_err(ExecuteError::AsyncFlush)?;
            }
            RequestType::GetDeviceId => {
                let (data_addr, data_len) = if self.data_descriptors.len() == 1 {
                    (self.data_descriptors[0].0, self.data_descriptors[0].1)
                } else {
                    return Err(ExecuteError::BadRequest(Error::TooManyDescriptors));
                };
                if (data_len as usize) < disk_id.len() {
                    return Err(ExecuteError::BadRequest(Error::InvalidOffset));
                }
                mem.write_slice(disk_id, data_addr)
                    .map_err(ExecuteError::Write)?;
                return Ok(false);
            }
            RequestType::Unsupported(t) => return Err(ExecuteError::Unsupported(t)),
        }

        Ok(true)
    }

    pub fn complete_async(&mut self, completed_data_bytes: usize) -> result::Result<(), Error> {
        for aligned_operation in &self.aligned_operations {
            // We need to perform the copy after the data has been read inside
            // the aligned buffer in case we're reading data in. A short read
            // only initialized the completed prefix, so do not copy beyond it.
            if self.request_type == RequestType::In {
                let completed = completed_data_bytes
                    .saturating_sub(aligned_operation.data_offset)
                    .min(aligned_operation.size);
                // Safe because both buffers are valid for `completed` bytes.
                unsafe {
                    std::ptr::copy(
                        aligned_operation.aligned_ptr as *const u8,
                        aligned_operation.origin_ptr as *mut u8,
                        completed,
                    )
                };
            }
        }
        // Fragments can share a buffer. Finish all copies before freeing it.
        for op in self.aligned_operations.drain(..) {
            if let Some(layout) = op.layout {
                // SAFETY: only the original allocation has a layout.
                unsafe { dealloc(op.aligned_ptr as *mut u8, layout) };
            }
        }

        Ok(())
    }

    pub fn set_writeback(&mut self, writeback: bool) {
        self.writeback = writeback
    }
}

#[derive(Copy, Clone, Debug, Default, Serialize, Deserialize)]
#[repr(C, packed)]
pub struct VirtioBlockConfig {
    pub capacity: u64,
    pub size_max: u32,
    pub seg_max: u32,
    pub geometry: VirtioBlockGeometry,
    pub blk_size: u32,
    pub physical_block_exp: u8,
    pub alignment_offset: u8,
    pub min_io_size: u16,
    pub opt_io_size: u32,
    pub writeback: u8,
    pub unused: u8,
    pub num_queues: u16,
    pub max_discard_sectors: u32,
    pub max_discard_seg: u32,
    pub discard_sector_alignment: u32,
    pub max_write_zeroes_sectors: u32,
    pub max_write_zeroes_seg: u32,
    pub write_zeroes_may_unmap: u8,
    pub unused1: [u8; 3],
}
#[derive(Copy, Clone, Debug, Default, Serialize, Deserialize)]
#[repr(C, packed)]
pub struct VirtioBlockGeometry {
    pub cylinders: u16,
    pub heads: u8,
    pub sectors: u8,
}

// SAFETY: these data structures only contain a series of integers
unsafe impl ByteValued for VirtioBlockConfig {}
unsafe impl ByteValued for VirtioBlockGeometry {}

/// Check if io_uring for block device can be used on the current system, as
/// it correctly supports the expected io_uring features.
pub fn block_io_uring_is_supported() -> bool {
    let error_msg = "io_uring not supported:";

    // Check we can create an io_uring instance, which effectively verifies
    // that io_uring_setup() syscall is supported.
    let io_uring = match IoUring::new(1) {
        Ok(io_uring) => io_uring,
        Err(e) => {
            info!("{} failed to create io_uring instance: {}", error_msg, e);
            return false;
        }
    };

    let submitter = io_uring.submitter();

    let mut probe = Probe::new();

    // Check we can register a probe to validate supported operations.
    match submitter.register_probe(&mut probe) {
        Ok(_) => {}
        Err(e) => {
            info!("{} failed to register a probe: {}", error_msg, e);
            return false;
        }
    }

    // Check IORING_OP_FSYNC is supported
    if !probe.is_supported(opcode::Fsync::CODE) {
        info!("{} IORING_OP_FSYNC operation not supported", error_msg);
        return false;
    }

    // Check IORING_OP_READV is supported
    if !probe.is_supported(opcode::Readv::CODE) {
        info!("{} IORING_OP_READV operation not supported", error_msg);
        return false;
    }

    // Check IORING_OP_WRITEV is supported
    if !probe.is_supported(opcode::Writev::CODE) {
        info!("{} IORING_OP_WRITEV operation not supported", error_msg);
        return false;
    }

    true
}

pub trait AsyncAdaptor<F>
where
    F: Read + Write + Seek,
{
    fn read_vectored_sync(
        &mut self,
        offset: libc::off_t,
        iovecs: Vec<libc::iovec>,
        user_data: u64,
        eventfd: &EventFd,
        completion_list: &mut Vec<(u64, i32)>,
    ) -> AsyncIoResult<()> {
        // Convert libc::iovec into IoSliceMut
        let mut slices = Vec::new();
        for iovec in iovecs.iter() {
            slices.push(IoSliceMut::new(unsafe { std::mem::transmute(*iovec) }));
        }

        let result = {
            let mut file = self.file();

            // Move the cursor to the right offset
            file.seek(SeekFrom::Start(offset as u64))
                .map_err(AsyncIoError::ReadVectored)?;

            let mut r = 0;
            'buffers: for b in slices.iter_mut() {
                let mut read = 0;
                while read < b.len() {
                    let count = loop {
                        match file.read(&mut b[read..]) {
                            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
                            result => break result.map_err(AsyncIoError::ReadVectored)?,
                        }
                    };
                    if count == 0 {
                        break 'buffers;
                    }
                    read += count;
                    r += count;
                }
            }
            r
        };

        let result = i32::try_from(result).map_err(|_| {
            AsyncIoError::ReadVectored(io::Error::new(
                io::ErrorKind::InvalidData,
                "byte count exceeds completion range",
            ))
        })?;
        completion_list.push((user_data, result));
        eventfd.write(1).unwrap();

        Ok(())
    }

    fn write_vectored_sync(
        &mut self,
        offset: libc::off_t,
        iovecs: Vec<libc::iovec>,
        user_data: u64,
        eventfd: &EventFd,
        completion_list: &mut Vec<(u64, i32)>,
    ) -> AsyncIoResult<()> {
        // Convert libc::iovec into IoSlice
        let mut slices = Vec::new();
        for iovec in iovecs.iter() {
            slices.push(IoSlice::new(unsafe { std::mem::transmute(*iovec) }));
        }

        let result = {
            let mut file = self.file();

            // Move the cursor to the right offset
            file.seek(SeekFrom::Start(offset as u64))
                .map_err(AsyncIoError::WriteVectored)?;

            let mut r = 0;
            for b in slices.iter() {
                let mut written = 0;
                while written < b.len() {
                    let count = loop {
                        match file.write(&b[written..]) {
                            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
                            result => break result.map_err(AsyncIoError::WriteVectored)?,
                        }
                    };
                    if count == 0 {
                        return Err(AsyncIoError::WriteVectored(io::Error::new(
                            io::ErrorKind::WriteZero,
                            "failed to write whole buffer",
                        )));
                    }
                    written += count;
                    r += count;
                }
            }
            r
        };

        let result = i32::try_from(result).map_err(|_| {
            AsyncIoError::WriteVectored(io::Error::new(
                io::ErrorKind::InvalidData,
                "byte count exceeds completion range",
            ))
        })?;
        completion_list.push((user_data, result));
        eventfd.write(1).unwrap();

        Ok(())
    }

    fn fsync_sync(
        &mut self,
        user_data: Option<u64>,
        eventfd: &EventFd,
        completion_list: &mut Vec<(u64, i32)>,
    ) -> AsyncIoResult<()> {
        let result: i32 = {
            let mut file = self.file();

            // Flush
            file.flush().map_err(AsyncIoError::Fsync)?;

            0
        };

        if let Some(user_data) = user_data {
            completion_list.push((user_data, result));
            eventfd.write(1).unwrap();
        }

        Ok(())
    }

    fn file(&mut self) -> MutexGuard<F>;
}

pub enum ImageType {
    FixedVhd,
    Qcow2,
    Raw,
    Vhdx,
}

#[cfg(test)]
mod tests {
    use super::AsyncAdaptor;
    use std::io::{self, Cursor, Read, Seek, SeekFrom, Write};
    use std::sync::{Mutex, MutexGuard};
    use vmm_sys_util::eventfd::EventFd;

    struct ShortIo {
        inner: Cursor<Vec<u8>>,
        max_read: usize,
        max_write: usize,
        interrupted_reads: usize,
        interrupted_writes: usize,
    }

    impl ShortIo {
        fn new(data: Vec<u8>, max_read: usize, max_write: usize) -> Self {
            Self {
                inner: Cursor::new(data),
                max_read,
                max_write,
                interrupted_reads: 0,
                interrupted_writes: 0,
            }
        }

        fn with_interrupts(mut self, reads: usize, writes: usize) -> Self {
            self.interrupted_reads = reads;
            self.interrupted_writes = writes;
            self
        }
    }

    impl Read for ShortIo {
        fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
            if self.interrupted_reads > 0 {
                self.interrupted_reads -= 1;
                return Err(io::Error::from(io::ErrorKind::Interrupted));
            }
            let len = buf.len().min(self.max_read);
            self.inner.read(&mut buf[..len])
        }
    }

    impl Write for ShortIo {
        fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
            if self.interrupted_writes > 0 {
                self.interrupted_writes -= 1;
                return Err(io::Error::from(io::ErrorKind::Interrupted));
            }
            let len = buf.len().min(self.max_write);
            self.inner.write(&buf[..len])
        }

        fn flush(&mut self) -> io::Result<()> {
            self.inner.flush()
        }
    }

    impl Seek for ShortIo {
        fn seek(&mut self, pos: SeekFrom) -> io::Result<u64> {
            self.inner.seek(pos)
        }
    }

    struct TestAdaptor {
        file: Mutex<ShortIo>,
    }

    impl AsyncAdaptor<ShortIo> for TestAdaptor {
        fn file(&mut self) -> MutexGuard<'_, ShortIo> {
            self.file.lock().unwrap()
        }
    }

    fn mutable_iovec(buf: &mut [u8]) -> libc::iovec {
        libc::iovec {
            iov_base: buf.as_mut_ptr().cast(),
            iov_len: buf.len(),
        }
    }

    fn iovec(buf: &[u8]) -> libc::iovec {
        libc::iovec {
            iov_base: buf.as_ptr().cast_mut().cast(),
            iov_len: buf.len(),
        }
    }

    #[test]
    fn test_async_adaptor_read_vectored_sync_handles_partial_reads() {
        let mut adaptor = TestAdaptor {
            file: Mutex::new(ShortIo::new(b"0123456789".to_vec(), 2, usize::MAX)),
        };
        let mut first = [0; 3];
        let mut second = [0; 4];
        let mut third = [0; 2];
        let iovecs = vec![
            mutable_iovec(&mut first),
            mutable_iovec(&mut second),
            mutable_iovec(&mut third),
        ];
        let eventfd = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut completions = Vec::new();

        adaptor
            .read_vectored_sync(1, iovecs, 42, &eventfd, &mut completions)
            .unwrap();

        assert_eq!(&first, b"123");
        assert_eq!(&second, b"4567");
        assert_eq!(&third, b"89");
        assert_eq!(completions, vec![(42, 9)]);
        assert_eq!(eventfd.read().unwrap(), 1);
    }

    #[test]
    fn test_async_adaptor_read_vectored_sync_stops_at_eof() {
        let mut adaptor = TestAdaptor {
            file: Mutex::new(ShortIo::new(b"abcde".to_vec(), 2, usize::MAX)),
        };
        let mut first = [b'_'; 3];
        let mut second = [b'_'; 4];
        let mut third = [b'_'; 2];
        let iovecs = vec![
            mutable_iovec(&mut first),
            mutable_iovec(&mut second),
            mutable_iovec(&mut third),
        ];
        let eventfd = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut completions = Vec::new();

        adaptor
            .read_vectored_sync(0, iovecs, 43, &eventfd, &mut completions)
            .unwrap();

        assert_eq!(&first, b"abc");
        assert_eq!(&second, b"de__");
        assert_eq!(&third, b"__");
        assert_eq!(completions, vec![(43, 5)]);
        assert_eq!(eventfd.read().unwrap(), 1);
    }

    #[test]
    fn test_async_adaptor_read_vectored_sync_retries_interrupted() {
        let mut adaptor = TestAdaptor {
            file: Mutex::new(ShortIo::new(b"abcdef".to_vec(), 2, usize::MAX).with_interrupts(1, 0)),
        };
        let mut buf = [0; 6];
        let eventfd = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut completions = Vec::new();

        adaptor
            .read_vectored_sync(
                0,
                vec![mutable_iovec(&mut buf)],
                44,
                &eventfd,
                &mut completions,
            )
            .unwrap();

        assert_eq!(&buf, b"abcdef");
        assert_eq!(completions, vec![(44, 6)]);
        assert_eq!(eventfd.read().unwrap(), 1);
    }

    #[test]
    fn test_async_adaptor_write_vectored_sync_handles_partial_writes() {
        let mut adaptor = TestAdaptor {
            file: Mutex::new(ShortIo::new(vec![b'_'; 12], usize::MAX, 2)),
        };
        let first = b"abc";
        let second = b"defg";
        let third = b"hi";
        let iovecs = vec![iovec(first), iovec(second), iovec(third)];
        let eventfd = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut completions = Vec::new();

        adaptor
            .write_vectored_sync(1, iovecs, 44, &eventfd, &mut completions)
            .unwrap();

        assert_eq!(
            adaptor.file.lock().unwrap().inner.get_ref(),
            b"_abcdefghi__"
        );
        assert_eq!(completions, vec![(44, 9)]);
        assert_eq!(eventfd.read().unwrap(), 1);
    }

    #[test]
    fn test_async_adaptor_write_vectored_sync_retries_interrupted() {
        let mut adaptor = TestAdaptor {
            file: Mutex::new(ShortIo::new(vec![b'_'; 8], usize::MAX, 2).with_interrupts(0, 1)),
        };
        let eventfd = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut completions = Vec::new();

        adaptor
            .write_vectored_sync(1, vec![iovec(b"abcdef")], 45, &eventfd, &mut completions)
            .unwrap();

        assert_eq!(adaptor.file.lock().unwrap().inner.get_ref(), b"_abcdef_");
        assert_eq!(completions, vec![(45, 6)]);
        assert_eq!(eventfd.read().unwrap(), 1);
    }

    #[test]
    fn test_async_adaptor_write_vectored_sync_rejects_write_zero() {
        let mut adaptor = TestAdaptor {
            file: Mutex::new(ShortIo::new(Vec::new(), usize::MAX, 0)),
        };
        let iovecs = vec![iovec(b"abc")];
        let eventfd = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut completions = Vec::new();

        let err = adaptor
            .write_vectored_sync(0, iovecs, 45, &eventfd, &mut completions)
            .unwrap_err();

        match err {
            crate::async_io::AsyncIoError::WriteVectored(err) => {
                assert_eq!(err.kind(), io::ErrorKind::WriteZero)
            }
            other => panic!("unexpected error: {other:?}"),
        }
        assert!(completions.is_empty());
        assert_eq!(
            eventfd.read().unwrap_err().kind(),
            io::ErrorKind::WouldBlock
        );
    }

    #[test]
    #[ignore = "requires a filesystem supporting O_DIRECT with 512-byte alignment"]
    fn direct_raw_sector_split_across_descriptors() {
        use super::{async_io::AsyncIo, raw_sync::RawFileSync, Request, RequestType};
        use std::os::unix::io::AsRawFd;
        use vm_memory::{Bytes, GuestAddress, GuestMemoryMmap};
        use vmm_sys_util::tempfile::TempFile;

        let file = TempFile::new().unwrap().into_file();
        let fd = file.as_raw_fd();
        // SAFETY: the file is live and F_SETFL accepts these flags.
        assert_eq!(unsafe { libc::fcntl(fd, libc::F_SETFL, libc::O_DIRECT) }, 0);
        let mut io = RawFileSync::new(fd);
        assert!(io.requires_aligned_segments());
        let mem = GuestMemoryMmap::<()>::from_ranges(&[(GuestAddress(0), 0x4000)]).unwrap();
        let mut req = Request {
            request_type: RequestType::Out,
            sector: 0,
            status_addr: GuestAddress(0),
            data_descriptors: vec![
                (GuestAddress(512), 512),
                (GuestAddress(1024), 256),
                (GuestAddress(2049), 0),
                (GuestAddress(4097), 256),
                (GuestAddress(8192), 512),
            ],
            writeback: true,
            aligned_operations: Vec::new(),
        };
        for &(addr, len) in &req.data_descriptors {
            mem.write_slice(
                &vec![if addr == GuestAddress(1024) { 1 } else { 2 }; len as usize],
                addr,
            )
            .unwrap();
        }
        // The split group fits in two sectors with the prefix, but the
        // trailing whole sector would run past the end of a two-sector disk.
        assert!(matches!(
            req.execute_async(&mem, 2, &mut io, &[], 1),
            Err(super::ExecuteError::BadRequest(super::Error::InvalidOffset))
        ));
        assert_eq!(file.metadata().unwrap().len(), 0);
        assert!(req.aligned_operations.is_empty());
        req.execute_async(&mem, 3, &mut io, &[], 1).unwrap();
        assert_eq!(io.complete(), vec![(1, 1536)]);
        req.complete_async(1536).unwrap();
        req.request_type = RequestType::In;
        for &addr in &[GuestAddress(1024), GuestAddress(4097)] {
            mem.write_slice(&[0; 256], addr).unwrap();
        }
        req.execute_async(&mem, 3, &mut io, &[], 2).unwrap();
        assert_eq!(io.complete(), vec![(2, 1536)]);
        req.complete_async(512 + 256 + 8).unwrap();
        let mut read = [0u8; 256];
        mem.read_slice(&mut read, GuestAddress(1024)).unwrap();
        assert_eq!(read, [1; 256]);
        mem.read_slice(&mut read, GuestAddress(4097)).unwrap();
        assert_eq!(read[..8], [2; 8]);
        assert_eq!(read[8..], [0; 248]);
        assert!(req.aligned_operations.is_empty());
    }

    #[test]
    fn complete_async_copies_only_completed_short_read_prefix() {
        use super::{AlignedOperation, Request, RequestType, SECTOR_SIZE};
        use std::alloc::{alloc_zeroed, Layout};
        use vm_memory::GuestAddress;

        // Two bounce buffers laid out consecutively in the request's data
        // stream (data_offset 0 and `size`).
        let size = SECTOR_SIZE as usize;
        let layout = Layout::from_size_align(size, SECTOR_SIZE as usize).unwrap();

        // Aligned (host bounce) buffers pre-filled with a stale sentinel to
        // model uninitialized host memory that must not leak into the guest.
        // SAFETY: layout has non-zero size; both buffers are freed by
        // complete_async() via dealloc with the same layout.
        let aligned0 = unsafe { alloc_zeroed(layout) };
        let aligned1 = unsafe { alloc_zeroed(layout) };
        assert!(!aligned0.is_null() && !aligned1.is_null());
        // SAFETY: both allocations are valid for `size` bytes.
        unsafe {
            std::ptr::write_bytes(aligned0, 0xab, size);
            std::ptr::write_bytes(aligned1, 0xcd, size);
        }

        // Guest-visible destination buffers, initially zeroed.
        let mut origin0 = vec![0u8; size];
        let mut origin1 = vec![0u8; size];

        let mut request = Request {
            request_type: RequestType::In,
            sector: 0,
            data_descriptors: Vec::new(),
            status_addr: GuestAddress(0),
            writeback: true,
            aligned_operations: vec![
                AlignedOperation {
                    origin_ptr: origin0.as_mut_ptr() as u64,
                    aligned_ptr: aligned0 as u64,
                    size,
                    data_offset: 0,
                    layout: Some(layout),
                },
                AlignedOperation {
                    origin_ptr: origin1.as_mut_ptr() as u64,
                    aligned_ptr: aligned1 as u64,
                    size,
                    data_offset: size,
                    layout: Some(layout),
                },
            ],
        };

        // Short read: the first buffer plus only 8 bytes of the second one
        // were actually read from the backend.
        request.complete_async(size + 8).unwrap();

        // First buffer fully copied back.
        assert!(origin0.iter().all(|&b| b == 0xab));
        // Second buffer copied only up to the completed prefix; the remainder
        // stays zero so stale host bytes are never exposed to the guest.
        assert!(origin1[..8].iter().all(|&b| b == 0xcd));
        assert!(origin1[8..].iter().all(|&b| b == 0));
    }
}

const QCOW_MAGIC: u32 = 0x5146_49fb;
const VHDX_SIGN: u64 = 0x656C_6966_7864_6876;

/// Determine image type through file parsing.
pub fn detect_image_type(f: &mut File) -> std::io::Result<ImageType> {
    // We must create a buffer aligned on 512 bytes with a size being a
    // multiple of 512 bytes as the file might be opened with O_DIRECT flag.
    #[repr(align(512))]
    struct Sector {
        data: [u8; 512],
    }
    let mut s = Sector { data: [0; 512] };

    f.read_exact(&mut s.data)?;

    // Check 4 first bytes to get the header value and determine the image type
    let image_type = if u32::from_be_bytes(s.data[0..4].try_into().unwrap()) == QCOW_MAGIC {
        ImageType::Qcow2
    } else if vhd::is_fixed_vhd(f)? {
        ImageType::FixedVhd
    } else if u64::from_le_bytes(s.data[0..8].try_into().unwrap()) == VHDX_SIGN {
        ImageType::Vhdx
    } else {
        ImageType::Raw
    };

    Ok(image_type)
}
