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

//! Unified frontend-neutral device binding registry under `/run/cubestor/bindings/<major>:<minor>`.
//!
//! Every attached block device (NBD, NVMe, ublk, or future frontends) publishes
//! one small key=value record keyed by its kernel `<major>:<minor>`. External
//! control planes and observability agents can map cgroup/eBPF block device IDs
//! directly to Cubestor exports and verify device identity against `sysfs_ino`
//! to guard against kernel `<major>:<minor>` reuse (e.g., `259:*`).

use std::fs;
use std::io;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

pub const BINDINGS_DIR: &str = "/run/cubestor/bindings";
const BY_EXPORT_DIR: &str = "by-export";

static TMP_SEQ: AtomicU64 = AtomicU64::new(0);

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DeviceBinding {
    pub major: u32,
    pub minor: u32,
    pub frontend: String,
    pub dev: String,
    pub sysfs_ino: u64,
    pub export: String,
    pub instance: String,
    pub control: String,
    pub pid: u32,
    pub gen: u64,
}

impl DeviceBinding {
    pub fn file_name(&self) -> String {
        format!("{}:{}", self.major, self.minor)
    }

    pub fn encode(&self) -> String {
        let mut out = format!(
            "version=1\n\
             frontend={}\n\
             dev={}\n\
             sysfs_ino={}\n\
             export={}\n\
             instance={}\n",
            self.frontend, self.dev, self.sysfs_ino, self.export, self.instance,
        );
        if !self.control.is_empty() {
            out.push_str(&format!("control={}\n", self.control));
        }
        out.push_str(&format!("pid={}\ngen={}\n", self.pid, self.gen));
        out
    }

    pub fn decode(text: &str, major: u32, minor: u32) -> Option<Self> {
        let mut frontend = None;
        let mut dev = None;
        let mut sysfs_ino = None;
        let mut export = None;
        let mut instance = None;
        let mut control = String::new();
        let mut pid = 0u32;
        let mut gen = 0u64;
        for line in text.lines() {
            let Some((k, v)) = line.split_once('=') else {
                continue;
            };
            match k.trim() {
                "frontend" => frontend = Some(v.trim().to_string()),
                "dev" => dev = Some(v.trim().to_string()),
                "sysfs_ino" => sysfs_ino = v.trim().parse::<u64>().ok(),
                "export" => export = Some(v.trim().to_string()),
                "instance" => instance = Some(v.trim().to_string()),
                "control" => control = v.trim().to_string(),
                "pid" => {
                    if let Ok(n) = v.trim().parse::<u32>() {
                        pid = n;
                    }
                }
                "gen" => {
                    if let Ok(n) = v.trim().parse::<u64>() {
                        gen = n;
                    }
                }
                _ => {}
            }
        }
        Some(Self {
            major,
            minor,
            frontend: frontend.filter(|s| !s.is_empty())?,
            dev: dev.filter(|s| !s.is_empty())?,
            sysfs_ino: sysfs_ino?,
            export: export.filter(|s| !s.is_empty())?,
            instance: instance.filter(|s| !s.is_empty())?,
            control,
            pid,
            gen,
        })
    }
}

pub fn parse_major_minor(name: &str) -> Option<(u32, u32)> {
    let (maj, min) = name.split_once(':')?;
    if maj.is_empty() || min.is_empty() {
        return None;
    }
    Some((maj.parse::<u32>().ok()?, min.parse::<u32>().ok()?))
}

pub fn binding_path(dir: &Path, major: u32, minor: u32) -> PathBuf {
    dir.join(format!("{major}:{minor}"))
}

fn encode_export_key(export: &str) -> String {
    if export.is_empty() {
        return "%00".to_string();
    }
    let mut out = String::with_capacity(export.len());
    for (idx, &b) in export.as_bytes().iter().enumerate() {
        let safe = b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-') || (b == b'.' && idx > 0);
        if safe {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}

fn export_index_dir(dir: &Path, export: &str) -> PathBuf {
    dir.join(BY_EXPORT_DIR).join(encode_export_key(export))
}

fn export_index_entry(dir: &Path, export: &str, major: u32, minor: u32) -> PathBuf {
    export_index_dir(dir, export).join(format!("{major}:{minor}"))
}

fn write_export_index(dir: &Path, binding: &DeviceBinding) -> io::Result<()> {
    if binding.export.is_empty() {
        return Ok(());
    }
    let idx_dir = export_index_dir(dir, &binding.export);
    let entry = idx_dir.join(binding.file_name());
    for attempt in 0..2 {
        fs::create_dir_all(&idx_dir)?;
        match fs::File::create(&entry) {
            Ok(_) => return Ok(()),
            // A concurrent `remove_export_index` may have rmdir'd `idx_dir` between
            // `create_dir_all` and `File::create`; retry once.
            Err(err) if err.kind() == io::ErrorKind::NotFound && attempt == 0 => continue,
            Err(err) => return Err(err),
        }
    }
    Ok(())
}

fn remove_export_index(dir: &Path, export: &str, major: u32, minor: u32) {
    if export.is_empty() {
        return;
    }
    let idx_dir = export_index_dir(dir, export);
    let _ = fs::remove_file(idx_dir.join(format!("{major}:{minor}")));
    let _ = fs::remove_dir(&idx_dir);
    // If a concurrent attach reused the exact same `(major, minor, export)` while
    // we were unlinking the marker, restore its reverse-index entry.
    if let Some(live) = read_binding(dir, major, minor) {
        if live.export == export {
            let _ = write_export_index(dir, &live);
        }
    }
}

pub fn device_major_minor(dev_path: &Path) -> io::Result<(u32, u32)> {
    let meta = fs::metadata(dev_path)?;
    if (meta.mode() & libc::S_IFMT) != libc::S_IFBLK {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            format!("{} is not a block device", dev_path.display()),
        ));
    }
    let rdev = meta.rdev();
    Ok((libc::major(rdev), libc::minor(rdev)))
}

/// Read the kernfs inode number of `/sys/dev/block/<major>:<minor>` (following the symlink).
pub fn sysfs_block_ino(major: u32, minor: u32) -> io::Result<u64> {
    let path = format!("/sys/dev/block/{major}:{minor}");
    Ok(fs::metadata(&path)?.ino())
}

/// Lock-free monotonic generation number scoped to the current boot (matching tmpfs `/run`).
pub fn monotonic_gen() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: `&mut ts` is a valid `libc::timespec`.
    unsafe {
        libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut ts);
    }
    (ts.tv_sec as u64)
        .saturating_mul(1_000_000_000)
        .saturating_add(ts.tv_nsec as u64)
        .max(1)
}

/// Atomically write `<dir>/<major>:<minor>` via temp file + `rename` (no `fsync`; `/run` is tmpfs),
/// and update the secondary `<dir>/by-export/<export>/<major>:<minor>` index.
pub fn write_binding(dir: &Path, binding: &DeviceBinding) -> io::Result<()> {
    fs::create_dir_all(dir)?;
    let prev_export = read_binding(dir, binding.major, binding.minor).map(|b| b.export);
    let seq = TMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let tmp = dir.join(format!(
        ".{}_{}.{}.{}.tmp",
        binding.major,
        binding.minor,
        std::process::id(),
        seq
    ));
    let final_path = binding_path(dir, binding.major, binding.minor);
    fs::write(&tmp, binding.encode())?;
    if let Err(err) = fs::rename(&tmp, &final_path) {
        let _ = fs::remove_file(&tmp);
        return Err(err);
    }
    write_export_index(dir, binding)?;
    if let Some(old_export) = prev_export {
        if old_export != binding.export {
            remove_export_index(dir, &old_export, binding.major, binding.minor);
        }
    }
    Ok(())
}

pub fn read_binding(dir: &Path, major: u32, minor: u32) -> Option<DeviceBinding> {
    let text = fs::read_to_string(binding_path(dir, major, minor)).ok()?;
    DeviceBinding::decode(&text, major, minor)
}

/// O(1) lookup of bindings for `export` via `<dir>/by-export/<encoded>/`.
///
/// Validates each indexed `<major>:<minor>` against the primary binding file and
/// prunes stale markers whose primary record disappeared or moved to another export.
pub fn lookup_by_export(dir: &Path, export: &str) -> Vec<DeviceBinding> {
    if export.is_empty() {
        return Vec::new();
    }
    let idx_dir = export_index_dir(dir, export);
    let Ok(entries) = fs::read_dir(&idx_dir) else {
        return Vec::new();
    };
    let mut out = Vec::new();
    let mut pruned = false;
    for entry in entries.flatten() {
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if name.starts_with('.') {
            continue;
        }
        let Some((major, minor)) = parse_major_minor(&name) else {
            let _ = fs::remove_file(entry.path());
            pruned = true;
            continue;
        };
        match read_binding(dir, major, minor) {
            Some(binding) if binding.export == export => out.push(binding),
            _ => {
                let _ = fs::remove_file(export_index_entry(dir, export, major, minor));
                pruned = true;
            }
        }
    }
    if pruned {
        let _ = fs::remove_dir(&idx_dir);
    }
    out.sort_by_key(|b| (b.major, b.minor));
    out
}

pub fn list_bindings(dir: &Path) -> Vec<DeviceBinding> {
    let Ok(entries) = fs::read_dir(dir) else {
        return Vec::new();
    };
    let mut out = Vec::new();
    for entry in entries.flatten() {
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if name.starts_with('.') {
            continue;
        }
        let Some((major, minor)) = parse_major_minor(&name) else {
            continue;
        };
        let Ok(text) = fs::read_to_string(entry.path()) else {
            continue;
        };
        if let Some(binding) = DeviceBinding::decode(&text, major, minor) {
            out.push(binding);
        }
    }
    out.sort_by_key(|b| (b.major, b.minor));
    out
}

/// Inspect `dev_path`, populate a `DeviceBinding`, and atomically publish it under `dir`.
pub fn record_device(
    dir: &Path,
    dev_path: &Path,
    frontend: &str,
    export: &str,
    instance: &str,
    control: &str,
    pid: u32,
) -> io::Result<DeviceBinding> {
    let (major, minor) = device_major_minor(dev_path)?;
    let sysfs_ino = sysfs_block_ino(major, minor)?;
    let dev = dev_path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or_default()
        .to_string();
    let binding = DeviceBinding {
        major,
        minor,
        frontend: frontend.to_string(),
        dev,
        sysfs_ino,
        export: export.to_string(),
        instance: instance.to_string(),
        control: control.to_string(),
        pid,
        gen: monotonic_gen(),
    };
    write_binding(dir, &binding)?;
    Ok(binding)
}

/// Refresh an existing binding after daemon recovery (preserving `gen` when `sysfs_ino`
/// still matches), or create a fresh one if missing.
pub fn refresh_or_record_device(
    dir: &Path,
    dev_path: &Path,
    frontend: &str,
    export: &str,
    instance: &str,
    control: &str,
    pid: u32,
) -> io::Result<DeviceBinding> {
    let (major, minor) = device_major_minor(dev_path)?;
    let sysfs_ino = sysfs_block_ino(major, minor)?;
    let dev = dev_path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or_default()
        .to_string();
    let gen = match read_binding(dir, major, minor) {
        Some(prev)
            if prev.sysfs_ino == sysfs_ino
                && prev.frontend == frontend
                && prev.export == export
                && prev.gen != 0 =>
        {
            prev.gen
        }
        _ => monotonic_gen(),
    };
    let binding = DeviceBinding {
        major,
        minor,
        frontend: frontend.to_string(),
        dev,
        sysfs_ino,
        export: export.to_string(),
        instance: instance.to_string(),
        control: control.to_string(),
        pid,
        gen,
    };
    write_binding(dir, &binding)?;
    Ok(binding)
}

pub fn remove_by_major_minor(dir: &Path, major: u32, minor: u32) {
    let prev_export = read_binding(dir, major, minor).map(|b| b.export);
    let _ = fs::remove_file(binding_path(dir, major, minor));
    if let Some(export) = prev_export {
        remove_export_index(dir, &export, major, minor);
    }
}

/// Remove `<dir>/<major>:<minor>` only if the on-disk record still matches
/// `expected_ino` (when non-zero) and `expected_gen` (when `Some`).
/// Guards against deleting a freshly published binding when the kernel reuses
/// `<major>:<minor>` concurrently (e.g. dynamic `259:*` for NVMe/ublk or
/// static `43:*` for NBD).
pub fn remove_if_matches(
    dir: &Path,
    major: u32,
    minor: u32,
    expected_ino: u64,
    expected_gen: Option<u64>,
) {
    let Some(cur) = read_binding(dir, major, minor) else {
        return;
    };
    if expected_ino != 0 && cur.sysfs_ino != expected_ino {
        return;
    }
    if let Some(gen) = expected_gen {
        if cur.gen != gen {
            return;
        }
    }
    let _ = fs::remove_file(binding_path(dir, major, minor));
    remove_export_index(dir, &cur.export, major, minor);
}

/// Remove `<dir>/<major>:<minor>` only if its recorded `sysfs_ino` matches
/// `expected_ino` (or `expected_ino == 0`). Guards against deleting a freshly
/// published binding when the kernel reuses `<major>:<minor>` concurrently.
pub fn remove_if_ino_matches(dir: &Path, major: u32, minor: u32, expected_ino: u64) {
    remove_if_matches(dir, major, minor, expected_ino, None);
}

pub fn remove_by_dev_path(dir: &Path, dev_path: &Path) {
    if let Ok((major, minor)) = device_major_minor(dev_path) {
        remove_by_major_minor(dir, major, minor);
        return;
    }
    if let Some(dev_name) = dev_path.file_name().and_then(|n| n.to_str()) {
        remove_by_dev_name(dir, dev_name, None);
    }
}

pub fn remove_by_dev_name(dir: &Path, dev_name: &str, instance: Option<&str>) {
    for binding in list_bindings(dir) {
        if binding.dev != dev_name {
            continue;
        }
        if let Some(inst) = instance {
            if binding.instance != inst {
                continue;
            }
        }
        remove_by_major_minor(dir, binding.major, binding.minor);
    }
}

/// Verify that `binding` still refers to the live kernel block device it was written for.
pub fn verify_binding(binding: &DeviceBinding) -> bool {
    let Ok(ino) = sysfs_block_ino(binding.major, binding.minor) else {
        return false;
    };
    if ino != binding.sysfs_ino {
        return false;
    }
    if binding.frontend == "nbd" {
        let size_path = format!("/sys/block/{}/size", binding.dev);
        let sectors = fs::read_to_string(&size_path)
            .ok()
            .and_then(|s| s.trim().parse::<u64>().ok())
            .unwrap_or(0);
        if sectors == 0 {
            return false;
        }
    }
    true
}

/// Reconcile bindings owned by `instance` when `cubestord` starts:
/// - Remove stale entries whose kernel device disappeared or whose `sysfs_ino` changed.
/// - Refresh `pid` and `control` on surviving entries (preserving `gen`).
pub fn reconcile_for_instance(dir: &Path, instance: &str, control: &str, new_pid: u32) {
    reconcile_with_verifier(dir, instance, control, new_pid, verify_binding, |_| None);
}

/// Like [`reconcile_for_instance`], but consults `owns_dev` before refreshing
/// `pid`/`control`. When `owns_dev(&binding.dev)` returns `Some(false)`, the
/// kernel device is kept if still live (e.g. a ublk device left `QUIESCED`
/// after failed recovery) without falsely stamping `new_pid` onto it.
pub fn reconcile_for_instance_with_owner<O>(
    dir: &Path,
    instance: &str,
    control: &str,
    new_pid: u32,
    owns_dev: O,
) where
    O: FnMut(&str) -> Option<bool>,
{
    reconcile_with_verifier(dir, instance, control, new_pid, verify_binding, owns_dev);
}

fn reconcile_with_verifier<F, O>(
    dir: &Path,
    instance: &str,
    control: &str,
    new_pid: u32,
    mut is_live: F,
    mut owns_dev: O,
) where
    F: FnMut(&DeviceBinding) -> bool,
    O: FnMut(&str) -> Option<bool>,
{
    if instance.is_empty() {
        return;
    }
    for mut binding in list_bindings(dir) {
        if binding.instance != instance {
            continue;
        }
        if !is_live(&binding) {
            remove_by_major_minor(dir, binding.major, binding.minor);
            continue;
        }
        if owns_dev(&binding.dev) == Some(false) {
            let _ = write_export_index(dir, &binding);
            continue;
        }
        if binding.pid != new_pid || binding.control != control {
            binding.pid = new_pid;
            binding.control = control.to_string();
            let _ = write_binding(dir, &binding);
        } else {
            let _ = write_export_index(dir, &binding);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::{SystemTime, UNIX_EPOCH};

    fn temp_dir(tag: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "cubestor-bindings-{tag}-{}-{}",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn encode_decode_roundtrip_and_unknown_keys_ignored() {
        let b = DeviceBinding {
            major: 259,
            minor: 12,
            frontend: "ublk".to_string(),
            dev: "ublkb3".to_string(),
            sysfs_ino: 9876543,
            export: "vol-a".to_string(),
            instance: "127.0.0.1:10810".to_string(),
            control: "/run/cubestord.ctl".to_string(),
            pid: 4242,
            gen: 123456789,
        };
        let mut text = b.encode();
        text.push_str("future_field=ignored\n");
        let parsed = DeviceBinding::decode(&text, 259, 12).unwrap();
        assert_eq!(parsed, b);

        let no_ctl = DeviceBinding {
            control: String::new(),
            ..b.clone()
        };
        let encoded = no_ctl.encode();
        assert!(!encoded.contains("control="));
        assert_eq!(DeviceBinding::decode(&encoded, 259, 12).unwrap(), no_ctl);
    }

    #[test]
    fn reconcile_prunes_stale_and_refreshes_live_preserving_gen() {
        let dir = temp_dir("reconcile");
        let live = DeviceBinding {
            major: 259,
            minor: 0,
            frontend: "nvme".to_string(),
            dev: "nvme0n1".to_string(),
            sysfs_ino: 1001,
            export: "vol1".to_string(),
            instance: "127.0.0.1:4420".to_string(),
            control: String::new(),
            pid: 111,
            gen: 55555,
        };
        let stale = DeviceBinding {
            major: 259,
            minor: 1,
            frontend: "nvme".to_string(),
            dev: "nvme1n1".to_string(),
            sysfs_ino: 1002,
            export: "vol2".to_string(),
            instance: "127.0.0.1:4420".to_string(),
            control: String::new(),
            pid: 111,
            gen: 55556,
        };
        let other_instance = DeviceBinding {
            major: 43,
            minor: 0,
            frontend: "nbd".to_string(),
            dev: "nbd0".to_string(),
            sysfs_ino: 2001,
            export: "vol3".to_string(),
            instance: "127.0.0.1:10809".to_string(),
            control: String::new(),
            pid: 222,
            gen: 55557,
        };
        let unowned = DeviceBinding {
            major: 259,
            minor: 2,
            frontend: "ublk".to_string(),
            dev: "ublkb0".to_string(),
            sysfs_ino: 1003,
            export: "vol4".to_string(),
            instance: "127.0.0.1:4420".to_string(),
            control: String::new(),
            pid: 111,
            gen: 55558,
        };
        write_binding(&dir, &live).unwrap();
        write_binding(&dir, &stale).unwrap();
        write_binding(&dir, &unowned).unwrap();
        write_binding(&dir, &other_instance).unwrap();

        reconcile_with_verifier(
            &dir,
            "127.0.0.1:4420",
            "127.0.0.1:9100",
            999,
            |b| b.minor != 1,
            |dev| if dev == "ublkb0" { Some(false) } else { None },
        );

        let updated = read_binding(&dir, 259, 0).unwrap();
        assert_eq!(updated.pid, 999);
        assert_eq!(updated.control, "127.0.0.1:9100");
        assert_eq!(updated.gen, 55555);
        assert_eq!(read_binding(&dir, 259, 1), None);
        // Unowned live device retains old pid instead of claiming ownership.
        let kept_unowned = read_binding(&dir, 259, 2).unwrap();
        assert_eq!(kept_unowned.pid, 111);
        assert_eq!(read_binding(&dir, 43, 0), Some(other_instance));

        // Conditional removal respects both sysfs_ino and gen.
        remove_if_ino_matches(&dir, 259, 0, 9999);
        assert!(read_binding(&dir, 259, 0).is_some());
        remove_if_matches(&dir, 259, 0, 1001, Some(99999));
        assert!(read_binding(&dir, 259, 0).is_some());
        remove_if_matches(&dir, 259, 0, 1001, Some(55555));
        assert_eq!(read_binding(&dir, 259, 0), None);
        assert!(lookup_by_export(&dir, "vol1").is_empty());
        assert!(lookup_by_export(&dir, "vol2").is_empty());
        assert_eq!(lookup_by_export(&dir, "vol4").len(), 1);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn export_reverse_index_tracks_writes_overwrites_removals_and_prunes_stale() {
        let dir = temp_dir("by-export");
        let nvme = DeviceBinding {
            major: 259,
            minor: 3,
            frontend: "nvme".to_string(),
            dev: "nvme3n1".to_string(),
            sysfs_ino: 3001,
            export: "vol-shared".to_string(),
            instance: "127.0.0.1:4420".to_string(),
            control: String::new(),
            pid: 100,
            gen: 10,
        };
        let nbd = DeviceBinding {
            major: 43,
            minor: 2,
            frontend: "nbd".to_string(),
            dev: "nbd2".to_string(),
            sysfs_ino: 3002,
            export: "vol-shared".to_string(),
            instance: "127.0.0.1:10809".to_string(),
            control: String::new(),
            pid: 101,
            gen: 11,
        };
        write_binding(&dir, &nvme).unwrap();
        write_binding(&dir, &nbd).unwrap();

        // `list_bindings` ignores the `by-export` subdirectory.
        assert_eq!(list_bindings(&dir).len(), 2);
        assert_eq!(
            lookup_by_export(&dir, "vol-shared"),
            vec![nbd.clone(), nvme.clone()]
        );

        // Overwriting 259:3 with a different export removes it from `vol-shared`
        // and indexes it under `vol-reused`.
        let reused = DeviceBinding {
            export: "vol-reused".to_string(),
            sysfs_ino: 3003,
            gen: 12,
            ..nvme.clone()
        };
        write_binding(&dir, &reused).unwrap();
        assert_eq!(lookup_by_export(&dir, "vol-shared"), vec![nbd.clone()]);
        assert_eq!(lookup_by_export(&dir, "vol-reused"), vec![reused.clone()]);

        // Inject a stale marker for a vanished primary file and verify lazy pruning.
        let stale_marker = export_index_entry(&dir, "vol-ghost", 259, 99);
        fs::create_dir_all(stale_marker.parent().unwrap()).unwrap();
        fs::File::create(&stale_marker).unwrap();
        assert!(lookup_by_export(&dir, "vol-ghost").is_empty());
        assert!(!stale_marker.exists());
        assert!(!export_index_dir(&dir, "vol-ghost").exists());

        // Removal cleans up the reverse index and removes empty directories.
        remove_if_matches(&dir, 43, 2, 3002, Some(11));
        assert!(lookup_by_export(&dir, "vol-shared").is_empty());
        assert!(!export_index_dir(&dir, "vol-shared").exists());
        remove_by_major_minor(&dir, 259, 3);
        assert!(lookup_by_export(&dir, "vol-reused").is_empty());
        assert!(!export_index_dir(&dir, "vol-reused").exists());

        // Legacy binding written without `by-export` gets indexed on reconcile.
        fs::write(
            binding_path(&dir, 259, 7),
            DeviceBinding {
                major: 259,
                minor: 7,
                export: "vol-legacy".to_string(),
                ..nvme.clone()
            }
            .encode(),
        )
        .unwrap();
        assert!(lookup_by_export(&dir, "vol-legacy").is_empty());
        reconcile_with_verifier(&dir, "127.0.0.1:4420", "", 100, |_| true, |_| None);
        assert_eq!(lookup_by_export(&dir, "vol-legacy").len(), 1);

        // Empty export names are skipped rather than creating `%00` index churn.
        let empty = DeviceBinding {
            major: 43,
            minor: 9,
            export: String::new(),
            ..nbd.clone()
        };
        write_binding(&dir, &empty).unwrap();
        assert!(lookup_by_export(&dir, "").is_empty());
        assert!(!export_index_dir(&dir, "").exists());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn encode_export_key_avoids_traversal_and_collisions() {
        assert_eq!(encode_export_key("sb-abc_01.img"), "sb-abc_01.img");
        assert_eq!(encode_export_key("."), "%2E");
        assert_eq!(encode_export_key(".."), "%2E.");
        assert_eq!(encode_export_key("../etc"), "%2E.%2Fetc");
        assert_ne!(encode_export_key("a/b"), encode_export_key("a%2Fb"));
        assert_eq!(encode_export_key(""), "%00");
    }
}
