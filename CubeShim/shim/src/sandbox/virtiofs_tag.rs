// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use serde::Deserialize;
use sha2::{Digest, Sha256};

/// virtio spec 1.2, 5.11.4: the tag field is 36 bytes.
pub(crate) const VIRTIOFS_TAG_MAX_LEN: usize = 36;

/// One path segment. `.` and `..` would escape `/run/virtiofs`.
pub(crate) fn valid_virtiofs_tag(tag: &str) -> bool {
    !tag.is_empty()
        && tag.len() <= VIRTIOFS_TAG_MAX_LEN
        && !tag.contains('\0')
        && !tag.contains('/')
        && !tag.chars().any(char::is_whitespace)
        && tag != "."
        && tag != ".."
}

/// Tag stored on the virtiofs device.
///
/// A name that already fits is kept. A longer volume id is replaced with
/// `v` plus the first 32 hex characters of its SHA-256, which is 33 bytes.
/// The same input always produces the same tag. This must match Cubelet
/// `virtiofsDeviceTag` and the agent copy of this function.
pub(crate) fn resolve_virtiofs_tag(id: &str) -> Result<String, String> {
    if id.len() <= VIRTIOFS_TAG_MAX_LEN {
        if valid_virtiofs_tag(id) {
            return Ok(id.to_string());
        }
        return Err(format!("invalid virtiofs tag {:?}", id));
    }
    let digest = Sha256::digest(id.as_bytes());
    let mut hex = String::with_capacity(32);
    for byte in digest.iter().take(16) {
        hex.push_str(&format!("{:02x}", byte));
    }
    Ok(format!("v{}", hex))
}

const LEGACY_VIRTIO_RO: &str = "virtio_ro";
const LEGACY_VIRTIO_RW: &str = "virtio_rw";
const LEGACY_CONTAINER_RO: &str = "/.container_ro/";
const LEGACY_CONTAINER_RW: &str = "/.container_rw/";

#[derive(Deserialize)]
struct LegacyRootfsMount {
    #[serde(default)]
    virtiofs_id: String,
    #[serde(default)]
    virtiofs_source: String,
    #[serde(default)]
    container_dest: String,
}

#[derive(Deserialize)]
struct LegacyRootfsInfo {
    #[serde(default)]
    mounts: Vec<LegacyRootfsMount>,
}

#[derive(Deserialize)]
struct LegacyExecMount {
    #[serde(default)]
    source: String,
    #[serde(default)]
    dest: String,
}

/// Devices for this VM.
///
/// `cube.virtiofs.volumes` is used as sent. An older Cubelet only sends
/// `cube.virtiofs` (`virtio_ro` / `virtio_rw` plus allowed directories). Each
/// allowed directory becomes one device: the tag is the directory name, and
/// `shared_dir` is that directory. Container paths come from `cube.rootfs.info`
/// or `cube.propagation.exec.mounts`. No `virtio_rw` device is created.
pub(crate) fn load_virtiofs_devices(
    volumes_json: Option<&str>,
    legacy_json: Option<&str>,
    rootfs_json: Option<&str>,
    exec_mounts_json: Option<&str>,
) -> Result<Vec<super::config::VirtioFs>, String> {
    if let Some(raw) = volumes_json {
        let mut virtiofs = serde_json::from_str::<Vec<super::config::VirtioFs>>(raw)
            .map_err(|e| format!("parse {}: {}", super::config::ANNO_VIRTIOFS_VOLUMES, e))?;
        for fs in &mut virtiofs {
            fs.id = resolve_virtiofs_tag(&fs.id)?;
        }
        return Ok(virtiofs);
    }
    let Some(raw) = legacy_json else {
        return Ok(Vec::new());
    };
    let channels = serde_json::from_str::<Vec<super::config::VirtioFs>>(raw)
        .map_err(|e| format!("parse {}: {}", super::config::ANNO_VIRTIOFS, e))?;
    let mounts = legacy_container_mounts(rootfs_json, exec_mounts_json)?;
    expand_legacy_channels(&channels, &mounts)
}

fn expand_legacy_channels(
    channels: &[super::config::VirtioFs],
    mounts: &[(bool, String, String)],
) -> Result<Vec<super::config::VirtioFs>, String> {
    let mut devices = Vec::new();
    let mut seen = std::collections::HashSet::new();
    for channel in channels {
        if channel.id != LEGACY_VIRTIO_RO && channel.id != LEGACY_VIRTIO_RW {
            continue;
        }
        let Some(backend) = &channel.backendfs_config else {
            continue;
        };
        let Some(dirs) = &backend.allowed_dirs else {
            continue;
        };
        for dir in dirs {
            let dir = dir.trim();
            if dir.is_empty() {
                return Err(format!(
                    "legacy virtiofs {} has an empty allowed directory",
                    channel.id
                ));
            }
            let name = std::path::Path::new(dir)
                .file_name()
                .and_then(|name| name.to_str())
                .ok_or_else(|| format!("legacy virtiofs directory {:?} has no name", dir))?;
            let tag = resolve_virtiofs_tag(name)?;
            if !seen.insert(tag.clone()) {
                return Err(format!(
                    "legacy virtiofs directory name {:?} is used more than once",
                    name
                ));
            }
            let mut share = backend.clone();
            share.shared_dir = dir.to_string();
            share.allowed_dirs = None;
            let container_mounts = mounts
                .iter()
                .filter(|(read_only, mount_name, _)| {
                    *read_only == share.read_only && mount_name == name
                })
                .map(|(_, _, path)| super::config::VirtioFsMount {
                    container_path: path.clone(),
                    read_only: share.read_only,
                })
                .collect();
            devices.push(super::config::VirtioFs {
                id: tag,
                backendfs_config: Some(share),
                rate_limiter_config: channel.rate_limiter_config.clone(),
                mounts: container_mounts,
                ..Default::default()
            });
        }
    }
    Ok(devices)
}

fn legacy_container_mounts(
    rootfs_json: Option<&str>,
    exec_mounts_json: Option<&str>,
) -> Result<Vec<(bool, String, String)>, String> {
    let mut mounts = Vec::new();
    if let Some(raw) = rootfs_json {
        let info = serde_json::from_str::<LegacyRootfsInfo>(raw)
            .map_err(|e| format!("parse cube.rootfs.info: {}", e))?;
        for mount in info.mounts {
            let read_only = match mount.virtiofs_id.as_str() {
                LEGACY_VIRTIO_RO => true,
                LEGACY_VIRTIO_RW => false,
                _ => continue,
            };
            record_legacy_mount(
                &mut mounts,
                read_only,
                mount.virtiofs_source.trim(),
                mount.container_dest.trim(),
            )?;
        }
    }
    if let Some(raw) = exec_mounts_json {
        let execs = serde_json::from_str::<Vec<LegacyExecMount>>(raw)
            .map_err(|e| format!("parse cube.propagation.exec.mounts: {}", e))?;
        for mount in execs {
            let (read_only, name) =
                if let Some(name) = mount.source.strip_prefix(LEGACY_CONTAINER_RO) {
                    (true, name)
                } else if let Some(name) = mount.source.strip_prefix(LEGACY_CONTAINER_RW) {
                    (false, name)
                } else {
                    continue;
                };
            record_legacy_mount(&mut mounts, read_only, name.trim(), mount.dest.trim())?;
        }
    }
    Ok(mounts)
}

fn record_legacy_mount(
    mounts: &mut Vec<(bool, String, String)>,
    read_only: bool,
    name: &str,
    path: &str,
) -> Result<(), String> {
    if name.is_empty() || path.is_empty() {
        return Err(format!(
            "legacy virtiofs mount {:?} -> {:?} is incomplete",
            name, path
        ));
    }
    if let Some((_, _, existing)) = mounts
        .iter()
        .find(|(existing_ro, existing_name, _)| *existing_ro == read_only && existing_name == name)
    {
        if existing != path {
            return Err(format!(
                "legacy virtiofs {:?} is mounted at both {:?} and {:?}",
                name, existing, path
            ));
        }
        return Ok(());
    }
    mounts.push((read_only, name.to_string(), path.to_string()));
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolve_virtiofs_tag_keeps_a_short_name_and_hashes_a_long_one() {
        assert_eq!(resolve_virtiofs_tag("hostdir-0").unwrap(), "hostdir-0");
        let uuid = "123e4567-e89b-12d3-a456-426614174000";
        assert_eq!(uuid.len(), 36);
        assert_eq!(resolve_virtiofs_tag(uuid).unwrap(), uuid);

        let long = "a".repeat(37);
        let tag = resolve_virtiofs_tag(&long).unwrap();
        assert_eq!(tag, "v21ec055b38ce759cd4d0f477e9bdec2c");
        assert!(tag.len() <= VIRTIOFS_TAG_MAX_LEN);
        assert_eq!(resolve_virtiofs_tag(&tag).unwrap(), tag);

        assert!(resolve_virtiofs_tag("a/b").is_err());
        assert!(resolve_virtiofs_tag(".").is_err());
        assert!(resolve_virtiofs_tag("vol 1").is_err());
    }

    #[test]
    fn legacy_channels_become_one_device_per_directory() {
        let legacy = r#"[
            {"id":"virtio_rw","backendfs_config":{"shared_dir":"/share/rw","allowed_dirs":["/share/rw/hostdir-0"],"read_only":false,"cache":3}},
            {"id":"virtio_ro","backendfs_config":{"shared_dir":"/share/ro","allowed_dirs":["/share/ro/hostdir-1"],"read_only":true,"cache":3}}
        ]"#;
        let rootfs = r#"{"mounts":[
            {"virtiofs_id":"virtio_rw","virtiofs_source":"hostdir-0","container_dest":"/mnt/rw"},
            {"virtiofs_id":"virtio_ro","virtiofs_source":"hostdir-1","container_dest":"/mnt/ro"}
        ]}"#;
        let devices = load_virtiofs_devices(None, Some(legacy), Some(rootfs), None).unwrap();
        assert_eq!(devices.len(), 2);
        assert!(devices
            .iter()
            .all(|fs| fs.id != "virtio_rw" && fs.id != "virtio_ro"));
        let rw = devices.iter().find(|fs| fs.id == "hostdir-0").unwrap();
        assert_eq!(
            rw.backendfs_config.as_ref().unwrap().shared_dir,
            "/share/rw/hostdir-0"
        );
        assert!(rw.backendfs_config.as_ref().unwrap().allowed_dirs.is_none());
        assert!(!rw.backendfs_config.as_ref().unwrap().read_only);
        assert_eq!(rw.mounts[0].container_path, "/mnt/rw");
        let ro = devices.iter().find(|fs| fs.id == "hostdir-1").unwrap();
        assert!(ro.backendfs_config.as_ref().unwrap().read_only);
        assert_eq!(ro.mounts[0].container_path, "/mnt/ro");
    }

    #[test]
    fn legacy_exec_mounts_supply_container_paths() {
        let legacy = r#"[{"id":"virtio_rw","backendfs_config":{"shared_dir":"/share","allowed_dirs":["/share/hostdir-0"],"read_only":false,"cache":3}}]"#;
        let exec = r#"[{"source":"/.container_rw/hostdir-0","dest":"/data/vol"}]"#;
        let devices = load_virtiofs_devices(None, Some(legacy), None, Some(exec)).unwrap();
        assert_eq!(devices.len(), 1);
        assert_eq!(devices[0].id, "hostdir-0");
        assert_eq!(devices[0].mounts[0].container_path, "/data/vol");
    }

    #[test]
    fn volumes_annotation_is_not_rewritten_from_legacy_channels() {
        let volumes = r#"[{"id":"vol-1","backendfs_config":{"shared_dir":"/data/vol-1","read_only":false,"cache":3},"mounts":[{"container_path":"/mnt","read_only":false}]}]"#;
        let legacy = r#"[{"id":"virtio_rw","backendfs_config":{"shared_dir":"/share","allowed_dirs":["/share/other"],"read_only":false,"cache":3}}]"#;
        let devices = load_virtiofs_devices(Some(volumes), Some(legacy), None, None).unwrap();
        assert_eq!(devices.len(), 1);
        assert_eq!(devices[0].id, "vol-1");
    }

    #[test]
    fn empty_legacy_channels_create_no_virtio_rw_device() {
        let legacy = r#"[{"id":"virtio_rw","backendfs_config":{"shared_dir":"/empty","read_only":false,"cache":3}},{"id":"virtio_ro","backendfs_config":{"shared_dir":"/empty","read_only":true,"cache":3}}]"#;
        let devices = load_virtiofs_devices(None, Some(legacy), None, None).unwrap();
        assert!(devices.is_empty());
    }
}
