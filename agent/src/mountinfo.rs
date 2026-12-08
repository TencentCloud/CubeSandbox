// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Shared `/proc/self/mountinfo` parsing and mount descriptor helpers used by
//! `fsfreeze` and `fsresize`.

use std::ffi::OsString;
use std::fs::File;
use std::io::{BufRead, BufReader, Error};
use std::os::unix::ffi::OsStringExt;
use std::os::unix::io::AsRawFd;
use std::path::{Path, PathBuf};

use anyhow::{anyhow, Context, Result};

/// A mount entry from `/proc/self/mountinfo`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MountEntry {
    pub mount_point: PathBuf,
    pub fstype: String,
    pub source: String,
    pub device: libc::dev_t,
}

pub fn fstat(fd: libc::c_int) -> Result<libc::stat> {
    let mut stat = std::mem::MaybeUninit::<libc::stat>::uninit();
    let rc = unsafe { libc::fstat(fd, stat.as_mut_ptr()) };
    if rc < 0 {
        return Err(Error::last_os_error()).context("fstat");
    }
    Ok(unsafe { stat.assume_init() })
}

pub fn root_device() -> Result<libc::dev_t> {
    let file = File::open("/").context("open /")?;
    Ok(fstat(file.as_raw_fd())?.st_dev)
}

/// Reads `/proc/self/mountinfo` and returns the last (topmost stacked) entry
/// whose mount point is exactly `mount_point`.
pub fn lookup_mount(mount_point: &Path) -> Result<MountEntry> {
    let file = File::open("/proc/self/mountinfo").context("open /proc/self/mountinfo")?;
    lookup_mount_in(BufReader::new(file), mount_point)
}

pub fn lookup_mount_in<R: BufRead>(reader: R, mount_point: &Path) -> Result<MountEntry> {
    let mut matched: Option<MountEntry> = None;
    for line in reader.lines() {
        let line = line.context("read /proc/self/mountinfo")?;
        if let Some(entry) = parse_mountinfo_line(&line) {
            if entry.mount_point == mount_point {
                matched = Some(entry);
            }
        }
    }
    matched.ok_or_else(|| anyhow!("{} is not a mount point", mount_point.display()))
}

/// Parses one mountinfo line:
/// `36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext4 /dev/vda rw`
pub fn parse_mountinfo_line(line: &str) -> Option<MountEntry> {
    let (before, after) = line.split_once(" - ")?;
    let fields: Vec<&str> = before.split(' ').collect();
    if fields.len() < 5 {
        return None;
    }
    let (major, minor) = fields[2].split_once(':')?;
    let major: u32 = major.parse().ok()?;
    let minor: u32 = minor.parse().ok()?;
    let mount_point = PathBuf::from(OsString::from_vec(unescape_mount_bytes(fields[4])));

    let mut after_fields = after.split(' ');
    let fstype = after_fields.next()?.to_string();
    let source = String::from_utf8_lossy(&unescape_mount_bytes(after_fields.next()?)).into_owned();

    Some(MountEntry {
        mount_point,
        fstype,
        source,
        device: libc::makedev(major, minor),
    })
}

/// Decodes octal escapes (`\ooo`) in mountinfo fields at the byte level so
/// multi-byte UTF-8 paths are preserved intact.
fn unescape_mount_bytes(raw: &str) -> Vec<u8> {
    let bytes = raw.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'\\' && i + 3 < bytes.len() {
            let oct = &bytes[i + 1..i + 4];
            if oct.iter().all(|b| (b'0'..=b'7').contains(b)) {
                let val = ((oct[0] - b'0') << 6) | ((oct[1] - b'0') << 3) | (oct[2] - b'0');
                out.push(val);
                i += 4;
                continue;
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_ext4_mount_entry() {
        let line =
            "36 35 253:0 / /run/blk-cube/vda rw,noatime shared:1 - ext4 /dev/vda rw,barrier=0";
        let entry = parse_mountinfo_line(line).expect("mount entry");
        assert_eq!(entry.mount_point, PathBuf::from("/run/blk-cube/vda"));
        assert_eq!(entry.fstype, "ext4");
        assert_eq!(entry.source, "/dev/vda");
        assert_eq!(entry.device, libc::makedev(253, 0));
    }

    #[test]
    fn decodes_escaped_and_utf8_mount_point() {
        let line = "36 35 98:0 / /run/block\\040cube/中文 rw - ext4 /dev/vdb rw";
        let entry = parse_mountinfo_line(line).expect("mount entry");
        assert_eq!(entry.mount_point, PathBuf::from("/run/block cube/中文"));
    }

    #[test]
    fn lookup_mount_picks_last_stacked_entry() {
        let raw = concat!(
            "30 29 253:0 / /run/blk-cube/vda rw - ext4 /dev/vda rw\n",
            "31 30 253:1 / /run/blk-cube/vda rw - ext4 /dev/vdb rw\n",
        );
        let entry = lookup_mount_in(raw.as_bytes(), Path::new("/run/blk-cube/vda")).unwrap();
        assert_eq!(entry.source, "/dev/vdb");
    }

    #[test]
    fn ignores_malformed_lines() {
        assert!(parse_mountinfo_line("garbage").is_none());
        assert!(parse_mountinfo_line("1 2 notadev /a /b rw - ext4 x rw").is_none());
    }
}
