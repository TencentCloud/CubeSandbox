// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use serde::Deserialize;
use serde::Serialize;

use crate::common::utils::CPath;

use super::disk::MNT_OPT_SRC;
pub const ANNO_VFIO_DISK: &str = "cube.vfio.disk";
pub const ANNO_VFIO_DISK_RM: &str = "cube.vfio.disk.rm";

pub const ANNO_VFIO_NET: &str = "cube.vfio.net";

const GUEST_PCI_MOUNT_DIR_PREFIX: &str = "/run/cube-containers/sandbox/blk-cube/";
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Device {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub bdf: String,
    #[serde(default)]
    pub sysfs_dev: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct DeviceDisk {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub bdf: String,
    #[serde(default)]
    pub sysfs_dev: String,
    #[serde(default)]
    pub guest_pci: String,
    #[serde(default)]
    pub platform: bool,
    #[serde(default)]
    pub fs_type: String,
    #[serde(default)]
    pub source_dir: String,
    /// 磁盘是否需要被格式化
    #[serde(default)]
    pub need_format: bool,

    /// 磁盘的配额大小，单位为字节
    #[serde(default)]
    pub fs_quota: u64,

    #[serde(default)]
    pub need_resize: bool,
}

impl DeviceDisk {
    pub fn get_mount_point(&self) -> String {
        format!("{}{}", GUEST_PCI_MOUNT_DIR_PREFIX, self.guest_pci.clone())
    }

    pub fn guest_pci_source(&self, options: &Option<Vec<String>>) -> String {
        self.guest_pci_source_with_subdir(options, self.source_dir.clone())
    }

    pub fn guest_pci_source_with_subdir(
        &self,
        options: &Option<Vec<String>>,
        mut subdir: String,
    ) -> String {
        let mut src = CPath::new(self.get_mount_point().as_str());

        if let Some(opts) = options {
            let target = format!("{}=", MNT_OPT_SRC);
            for opt in opts.iter() {
                if opt.starts_with(target.as_str()) {
                    subdir = opt[target.len()..].to_string();
                    break;
                }
            }
        }
        src.join(subdir.as_str());
        src.join(self.source_dir.as_str());
        src.to_str()
            .unwrap_or_else(|| panic!("Invalid path string:{:?}", src))
            .to_string()
    }

    pub fn driver_opt(&self) -> Vec<String> {
        let mut opt = Vec::new();
        if self.fs_quota != 0 {
            opt.push(format!("ext4-quota={}", self.fs_quota / 1024 / 1024));
        }
        opt
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn disk() -> DeviceDisk {
        DeviceDisk {
            id: "disk-1".into(),
            bdf: "0000:00:06.0".into(),
            sysfs_dev: "/sys/bus/pci/devices/0000:00:06.0".into(),
            guest_pci: "00:06.0".into(),
            platform: false,
            fs_type: "ext4".into(),
            source_dir: "/".into(),
            need_format: false,
            fs_quota: 0,
            need_resize: false,
        }
    }

    #[test]
    fn device_disk_deserializes_annotation_with_defaults() {
        // Cubelet serializes the annotation; missing fields must default
        // instead of failing the whole sandbox create.
        let d: DeviceDisk =
            serde_json::from_str(r#"{"id":"d1","guest_pci":"00:06.0","fs_type":"ext4"}"#).unwrap();
        assert_eq!(d.id, "d1");
        assert_eq!(d.guest_pci, "00:06.0");
        assert_eq!(d.fs_type, "ext4");
        assert!(d.bdf.is_empty());
        assert!(d.sysfs_dev.is_empty());
        assert!(d.source_dir.is_empty());
        assert!(!d.platform);
        assert!(!d.need_format);
        assert!(!d.need_resize);
        assert_eq!(d.fs_quota, 0);
    }

    #[test]
    fn device_deserializes_empty_json() {
        let d: Device = serde_json::from_str("{}").unwrap();
        assert!(d.id.is_empty());
        assert!(d.bdf.is_empty());
        assert!(d.sysfs_dev.is_empty());
    }

    #[test]
    fn mount_point_lands_under_sandbox_blk_cube_dir() {
        assert_eq!(
            disk().get_mount_point(),
            "/run/cube-containers/sandbox/blk-cube/00:06.0"
        );
    }

    #[test]
    fn guest_pci_source_defaults_to_device_root_dir() {
        // Cubelet emits source_dir="/" for blk-cube disks: without a
        // blk-cube-source mount option the whole device dir is the mount
        // source (the trailing separator comes from CPath::join("/")).
        assert_eq!(
            disk().guest_pci_source(&None),
            "/run/cube-containers/sandbox/blk-cube/00:06.0/"
        );
    }

    #[test]
    fn guest_pci_source_blk_cube_source_opt_overrides_subdir() {
        let opts = Some(vec!["ro".to_string(), "blk-cube-source=/data".to_string()]);
        // CPath::join strips the leading '/', so the absolute option target
        // stays confined under the sandbox blk-cube dir instead of escaping it.
        assert_eq!(
            disk().guest_pci_source(&opts),
            "/run/cube-containers/sandbox/blk-cube/00:06.0/data/"
        );
    }

    #[test]
    fn guest_pci_source_ignores_opts_without_source_key() {
        let opts = Some(vec!["ro".to_string(), "quota=1024".to_string()]);
        assert_eq!(
            disk().guest_pci_source(&opts),
            "/run/cube-containers/sandbox/blk-cube/00:06.0/"
        );
    }

    #[test]
    fn guest_pci_source_first_source_opt_wins() {
        let opts = Some(vec![
            "blk-cube-source=/first".to_string(),
            "blk-cube-source=/second".to_string(),
        ]);
        assert_eq!(
            disk().guest_pci_source(&opts),
            "/run/cube-containers/sandbox/blk-cube/00:06.0/first/"
        );
    }

    #[test]
    fn driver_opt_reports_quota_in_mib() {
        let mut d = disk();
        assert!(d.driver_opt().is_empty());
        d.fs_quota = 100 * 1024 * 1024;
        assert_eq!(d.driver_opt(), vec!["ext4-quota=100".to_string()]);
    }
}
