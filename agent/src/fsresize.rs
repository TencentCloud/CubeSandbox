// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Online ext4 rootfs expansion inside the guest.
//!
//! After the hypervisor exposes an expanded virtio-blk rootfs capacity (either
//! via snapshot restore + config-change interrupt or via cold boot on an
//! expanded fs-only snapshot volume), the shim calls `ResizeRootfs` before
//! releasing the sandbox to `postStart` hooks, probes, or user traffic.

use std::fs::File;
use std::io::{Read, Seek, SeekFrom};
use std::os::unix::fs::MetadataExt;
use std::os::unix::io::AsRawFd;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

use anyhow::{anyhow, ensure, Context, Result};
use slog::Logger;

use crate::mountinfo::{fstat, lookup_mount, root_device};

#[cfg(target_env = "musl")]
type IoctlRequestType = libc::c_int;
#[cfg(target_env = "gnu")]
type IoctlRequestType = libc::c_ulong;

// _IOR(0x12, 114, size_t) from linux/fs.h (returns block device size in bytes as u64).
const BLKGETSIZE64_IOCTL: libc::c_ulong = 0x8008_1272;
// _IOW('f', 16, __u64) from linux/ext4.h (online ext4 resize to target block count).
const EXT4_IOC_RESIZE_FS: libc::c_ulong = 0x4008_6610;

const EXT4_SUPERBLOCK_OFFSET: u64 = 1024;
const EXT4_SUPERBLOCK_LEN: usize = 1024;
const EXT4_SUPER_MAGIC: u16 = 0xEF53;
const EXT4_FEATURE_INCOMPAT_64BIT: u32 = 0x0080;

const DEVICE_CAPACITY_WAIT_TIMEOUT: Duration = Duration::from_secs(10);
const DEVICE_CAPACITY_POLL_INTERVAL: Duration = Duration::from_millis(25);
const SUPERBLOCK_VERIFY_RETRIES: usize = 10;
const SUPERBLOCK_VERIFY_INTERVAL: Duration = Duration::from_millis(50);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ResizeResult {
    pub device_size_bytes: u64,
    pub filesystem_size_bytes: u64,
    pub block_size_bytes: u64,
    pub block_count: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct Ext4SuperblockSize {
    block_size: u64,
    block_count: u64,
}

/// Online-resizes the mounted ext4 filesystem at `mount_point` to match its
/// underlying block device, waiting up to `DEVICE_CAPACITY_WAIT_TIMEOUT` for
/// the guest kernel to observe `expected_device_size_bytes` when non-zero.
pub async fn resize_mounted_rootfs(
    logger: &Logger,
    mount_point: &Path,
    expected_device_size_bytes: u64,
) -> Result<ResizeResult> {
    ensure!(
        mount_point.is_absolute(),
        "resize target must be an absolute path"
    );
    ensure!(
        mount_point != Path::new("/"),
        "refusing to resize the guest init root filesystem"
    );

    let entry = lookup_mount(mount_point)?;
    ensure!(
        entry.fstype == "ext4",
        "unsupported filesystem {} on {}",
        entry.fstype,
        mount_point.display()
    );
    ensure!(
        entry.source.starts_with("/dev/"),
        "mount {} source {} is not a block device path",
        mount_point.display(),
        entry.source
    );

    let mount_file = File::open(mount_point)
        .with_context(|| format!("open resize target {}", mount_point.display()))?;
    let mount_fd = mount_file.as_raw_fd();

    let target_stat = fstat(mount_fd)?;
    ensure!(
        target_stat.st_dev != root_device()?,
        "refusing to resize the guest init root filesystem"
    );
    ensure!(
        target_stat.st_dev == entry.device,
        "mount entry {} does not match the opened descriptor",
        mount_point.display()
    );

    let dev_path = PathBuf::from(&entry.source);
    let dev_meta = std::fs::metadata(&dev_path)
        .with_context(|| format!("stat block device {}", dev_path.display()))?;
    ensure!(
        (dev_meta.mode() & libc::S_IFMT) == libc::S_IFBLK,
        "mount source {} is not a block device",
        dev_path.display()
    );

    let device_size_bytes = wait_for_device_capacity(&dev_path, expected_device_size_bytes).await?;

    let sb_dev_path = dev_path.clone();
    let cur_sb = tokio::task::spawn_blocking(move || read_ext4_superblock_size(&sb_dev_path))
        .await
        .map_err(|e| anyhow!("read ext4 superblock task join error: {e}"))??;
    let target_blocks = device_size_bytes / cur_sb.block_size;
    ensure!(
        target_blocks > 0,
        "computed target ext4 block count is zero (device_bytes={}, block_size={})",
        device_size_bytes,
        cur_sb.block_size
    );

    info!(
        logger,
        "running online ext4 resize on {} (mount={}, device_bytes={}, expected_bytes={}, cur_blocks={}, target_blocks={}, block_size={})",
        dev_path.display(),
        mount_point.display(),
        device_size_bytes,
        expected_device_size_bytes,
        cur_sb.block_count,
        target_blocks,
        cur_sb.block_size
    );

    if target_blocks > cur_sb.block_count {
        run_online_ext4_resize(&mount_file, &dev_path, target_blocks).await?;
    }

    let (sb, vfs_bytes) = verify_ext4_expanded(
        &mount_file,
        &dev_path,
        device_size_bytes,
        expected_device_size_bytes,
    )
    .await?;

    info!(
        logger,
        "online ext4 resize succeeded on {} (device_bytes={}, fs_bytes={}, block_size={}, block_count={})",
        dev_path.display(),
        device_size_bytes,
        vfs_bytes,
        sb.block_size,
        sb.block_count
    );

    Ok(ResizeResult {
        device_size_bytes,
        filesystem_size_bytes: vfs_bytes,
        block_size_bytes: sb.block_size,
        block_count: sb.block_count,
    })
}

async fn wait_for_device_capacity(dev_path: &Path, expected_bytes: u64) -> Result<u64> {
    let file = File::open(dev_path)
        .with_context(|| format!("open block device {}", dev_path.display()))?;
    let deadline = Instant::now() + DEVICE_CAPACITY_WAIT_TIMEOUT;
    loop {
        let size_bytes = block_device_size_bytes_fd(file.as_raw_fd(), dev_path)?;
        if expected_bytes == 0 || size_bytes >= expected_bytes {
            ensure!(
                size_bytes > 0,
                "block device {} reported zero size",
                dev_path.display()
            );
            return Ok(size_bytes);
        }
        if Instant::now() >= deadline {
            return Err(anyhow!(
                "block device {} size {} bytes did not reach expected {} bytes within {}s (virtio-blk capacity update not observed)",
                dev_path.display(),
                size_bytes,
                expected_bytes,
                DEVICE_CAPACITY_WAIT_TIMEOUT.as_secs()
            ));
        }
        tokio::time::sleep(DEVICE_CAPACITY_POLL_INTERVAL).await;
    }
}

fn block_device_size_bytes_fd(fd: libc::c_int, dev_path: &Path) -> Result<u64> {
    let mut size_bytes: u64 = 0;
    let rc = unsafe { libc::ioctl(fd, BLKGETSIZE64_IOCTL as IoctlRequestType, &mut size_bytes) };
    if rc < 0 {
        return Err(std::io::Error::last_os_error())
            .with_context(|| format!("BLKGETSIZE64 {}", dev_path.display()));
    }
    Ok(size_bytes)
}

async fn run_online_ext4_resize(
    mount_file: &File,
    dev_path: &Path,
    target_blocks: u64,
) -> Result<()> {
    let ioctl_file = mount_file
        .try_clone()
        .context("clone mount fd for EXT4_IOC_RESIZE_FS")?;
    tokio::task::spawn_blocking(move || -> std::io::Result<()> {
        let mut blocks = target_blocks;
        let rc = unsafe {
            libc::ioctl(
                ioctl_file.as_raw_fd(),
                EXT4_IOC_RESIZE_FS as IoctlRequestType,
                &mut blocks,
            )
        };
        if rc < 0 {
            return Err(std::io::Error::last_os_error());
        }
        Ok(())
    })
    .await
    .map_err(|e| anyhow!("EXT4_IOC_RESIZE_FS task join error: {e}"))?
    .with_context(|| {
        format!(
            "EXT4_IOC_RESIZE_FS({}, target_blocks={}) failed",
            dev_path.display(),
            target_blocks
        )
    })
}

async fn verify_ext4_expanded(
    mount_file: &File,
    dev_path: &Path,
    device_size_bytes: u64,
    expected_device_size_bytes: u64,
) -> Result<(Ext4SuperblockSize, u64)> {
    let min_target_bytes = device_size_bytes.max(expected_device_size_bytes);
    let mut last_sb = None;
    let mut last_vfs_bytes = 0u64;

    for attempt in 0..SUPERBLOCK_VERIFY_RETRIES {
        let probe_file = mount_file
            .try_clone()
            .context("clone mount fd for ext4 resize verification")?;
        let probe_dev = dev_path.to_path_buf();
        // Fast path: EXT4_IOC_RESIZE_FS normally updates the superblock in the
        // block buffer cache before returning, so probe first without paying a
        // full-filesystem syncfs. Only sync on retries if the superblock still
        // looks stale, and keep all blocking syscalls off Tokio worker threads.
        let do_syncfs = attempt > 0;
        let (sb, vfs_bytes) =
            tokio::task::spawn_blocking(move || -> Result<(Ext4SuperblockSize, u64)> {
                let fd = probe_file.as_raw_fd();
                if do_syncfs {
                    unsafe {
                        libc::syncfs(fd);
                    }
                }
                let sb = read_ext4_superblock_size(&probe_dev)?;
                let vfs_bytes = statvfs_total_bytes(fd)?;
                Ok((sb, vfs_bytes))
            })
            .await
            .map_err(|e| anyhow!("ext4 resize verification task join error: {e}"))??;
        last_sb = Some(sb);
        last_vfs_bytes = vfs_bytes;

        if superblock_matches_device(sb, min_target_bytes) && vfs_bytes > 0 {
            return Ok((sb, vfs_bytes));
        }
        if attempt + 1 < SUPERBLOCK_VERIFY_RETRIES {
            tokio::time::sleep(SUPERBLOCK_VERIFY_INTERVAL).await;
        }
    }

    let sb = last_sb.unwrap();
    Err(anyhow!(
        "ext4 filesystem on {} did not expand to match device: blocks={} block_size={} ({} bytes) < target {} bytes (statvfs_total={} bytes)",
        dev_path.display(),
        sb.block_count,
        sb.block_size,
        sb.block_count.saturating_mul(sb.block_size),
        min_target_bytes,
        last_vfs_bytes
    ))
}

fn superblock_matches_device(sb: Ext4SuperblockSize, device_size_bytes: u64) -> bool {
    if sb.block_size == 0 {
        return false;
    }
    let expected_blocks = device_size_bytes / sb.block_size;
    expected_blocks > 0 && sb.block_count >= expected_blocks
}

fn read_ext4_superblock_size(dev_path: &Path) -> Result<Ext4SuperblockSize> {
    let mut file = File::open(dev_path)
        .with_context(|| format!("open {} to read ext4 superblock", dev_path.display()))?;
    file.seek(SeekFrom::Start(EXT4_SUPERBLOCK_OFFSET))
        .with_context(|| format!("seek ext4 superblock on {}", dev_path.display()))?;
    let mut buf = [0u8; EXT4_SUPERBLOCK_LEN];
    file.read_exact(&mut buf)
        .with_context(|| format!("read ext4 superblock on {}", dev_path.display()))?;
    parse_ext4_superblock_size(&buf)
}

fn parse_ext4_superblock_size(buf: &[u8]) -> Result<Ext4SuperblockSize> {
    ensure!(
        buf.len() >= EXT4_SUPERBLOCK_LEN,
        "ext4 superblock buffer too short: {}",
        buf.len()
    );
    let magic = u16::from_le_bytes([buf[0x38], buf[0x39]]);
    ensure!(
        magic == EXT4_SUPER_MAGIC,
        "invalid ext4 superblock magic: 0x{:04x}",
        magic
    );

    let log_block_size = u32::from_le_bytes([buf[0x18], buf[0x19], buf[0x1A], buf[0x1B]]);
    ensure!(
        log_block_size <= 6,
        "invalid ext4 s_log_block_size: {}",
        log_block_size
    );
    let block_size = 1024u64 << log_block_size;

    let blocks_lo = u32::from_le_bytes([buf[0x04], buf[0x05], buf[0x06], buf[0x07]]) as u64;
    let feature_incompat = u32::from_le_bytes([buf[0x60], buf[0x61], buf[0x62], buf[0x63]]);
    let blocks_hi = if (feature_incompat & EXT4_FEATURE_INCOMPAT_64BIT) != 0 {
        u32::from_le_bytes([buf[0x150], buf[0x151], buf[0x152], buf[0x153]]) as u64
    } else {
        0
    };

    Ok(Ext4SuperblockSize {
        block_size,
        block_count: (blocks_hi << 32) | blocks_lo,
    })
}

fn statvfs_total_bytes(fd: libc::c_int) -> Result<u64> {
    let mut st = std::mem::MaybeUninit::<libc::statvfs>::uninit();
    let rc = unsafe { libc::fstatvfs(fd, st.as_mut_ptr()) };
    if rc < 0 {
        return Err(std::io::Error::last_os_error()).context("fstatvfs");
    }
    let st = unsafe { st.assume_init() };
    let unit = if st.f_frsize > 0 {
        st.f_frsize as u64
    } else {
        st.f_bsize as u64
    };
    Ok((st.f_blocks as u64).saturating_mul(unit))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_32bit_and_64bit_ext4_superblock() {
        let mut buf = [0u8; EXT4_SUPERBLOCK_LEN];
        buf[0x38..0x3A].copy_from_slice(&EXT4_SUPER_MAGIC.to_le_bytes());
        buf[0x18..0x1C].copy_from_slice(&2u32.to_le_bytes()); // 4096 bytes
        buf[0x04..0x08].copy_from_slice(&1_048_576u32.to_le_bytes()); // 4 GiB

        let sb = parse_ext4_superblock_size(&buf).unwrap();
        assert_eq!(sb.block_size, 4096);
        assert_eq!(sb.block_count, 1_048_576);
        assert!(superblock_matches_device(sb, 4u64 << 30));
        assert!(!superblock_matches_device(sb, (4u64 << 30) + 4096));

        // 64-bit feature enabled with high bits set
        buf[0x60..0x64].copy_from_slice(&EXT4_FEATURE_INCOMPAT_64BIT.to_le_bytes());
        buf[0x150..0x154].copy_from_slice(&1u32.to_le_bytes());
        let sb64 = parse_ext4_superblock_size(&buf).unwrap();
        assert_eq!(sb64.block_count, (1u64 << 32) | 1_048_576);
    }

    #[test]
    fn rejects_invalid_ext4_superblock_magic() {
        let buf = [0u8; EXT4_SUPERBLOCK_LEN];
        let err = parse_ext4_superblock_size(&buf).unwrap_err();
        assert!(err.to_string().contains("invalid ext4 superblock magic"));
    }
}
