// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use crate::common::utils::Utils;
use crate::common::CResult;

use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::fs;
use std::io::{BufReader, Write};
use std::path::Path;

use crate::sandbox::disk::Disk as SbDisk;
use crate::sandbox::pmem::Pmem as SbPmem;
use cube_hypervisor::SNAPSHOT_VERSION;

use serde_json;

#[derive(Clone, Default, Serialize, Deserialize)]
pub struct SnapshotInfo {
    pub kernel_version: String,
    pub image_version: String,
    pub ch_version: String,
    /// Agent plane-file identity (`cube-agent/version` next to cube-agent.ext4).
    /// Optional for serde backward compat with old templates; restore only fails
    /// when both sides are `Some` and unequal (missing/`None` is allowed).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent_version: Option<String>,
    pub vm_res: VmRes,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory_vol_url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub app_snapshot_container_id: Option<String>,
}

#[derive(Clone, Default, Serialize, Deserialize)]
pub struct VmRes {
    pub cpu: u32,
    pub cpu_max: u32,
    pub memory: u64,
    #[serde(default)]
    pub memory_max: u64,
    pub disks: Vec<Disk>,
    pub pmems: Vec<Pmem>,
}

#[derive(Clone, Default, Serialize, Deserialize)]
pub struct Disk {
    pub fs_type: String,
    pub size: u64,
}

#[derive(Clone, Default, Serialize, Deserialize, PartialEq, Eq, Debug)]
pub struct Pmem {
    pub id: String,
    pub fs_type: String,
    pub size: Option<u64>,
    pub placeholder: bool,
}

impl SnapshotInfo {
    pub fn load(base: &str, cpu: u32, memory: u64) -> CResult<Self> {
        let pfile = Utils::get_snapshot_metadata_file(base, cpu, memory);
        let file = fs::File::open(pfile.clone())
            .map_err(|e| format!("load snapshot failed:{} file:{}", e, pfile))?;
        let reader = BufReader::new(file);
        let ss: SnapshotInfo = serde_json::from_reader(reader)
            .map_err(|e| format!("read snapshot metadata failed:{}", e))?;
        Ok(ss)
    }

    pub fn store(&self, target: &Path) -> CResult<()> {
        let data =
            serde_json::to_string(self).map_err(|e| format!("serialize metadata failed:{}", e))?;
        let mut file = fs::File::create(target)
            .map_err(|e| format!("open {} failed:{}", target.display(), e))?;
        file.write_all(data.as_bytes())
            .map_err(|e| format!("write {} failed:{}", target.display(), e))
    }

    pub fn new(cpu: u32, memory: u64) -> Self {
        Self::new_with_limits(cpu, cpu, memory, memory)
    }

    pub fn new_with_limits(cpu: u32, cpu_max: u32, memory: u64, memory_max: u64) -> Self {
        SnapshotInfo {
            vm_res: VmRes {
                cpu,
                cpu_max: if cpu_max > 0 { cpu_max } else { cpu },
                memory,
                memory_max: if memory_max > 0 { memory_max } else { memory },
                disks: Vec::<Disk>::new(),
                pmems: Vec::<Pmem>::new(),
            },
            ch_version: SNAPSHOT_VERSION.to_string(),
            ..Default::default()
        }
    }

    pub fn set_kernel_version(&mut self, kernel: &str) -> CResult<()> {
        self.kernel_version = Utils::get_kernel_version(kernel)?;
        Ok(())
    }

    pub fn set_image_version(&mut self) -> CResult<()> {
        self.image_version = Utils::get_image_version()?;
        Ok(())
    }

    pub fn set_image_version_for_path(&mut self, os_image_path: &str) -> CResult<()> {
        self.image_version = Utils::get_image_version_for_path(os_image_path)?;
        Ok(())
    }

    pub fn set_agent_version(&mut self, agent_path: &str) -> CResult<()> {
        self.agent_version = Some(Utils::get_agent_version(agent_path)?);
        Ok(())
    }

    pub fn set_disks(&mut self, disks: &[SbDisk]) {
        for d in disks.iter() {
            let disk = Disk {
                size: d.size,
                fs_type: d.fs_type.clone(),
            };
            self.vm_res.disks.push(disk);
        }
    }

    pub fn set_pmems(&mut self, pmems: &[SbPmem]) {
        for p in pmems.iter() {
            let pmem = Pmem {
                id: p.id.clone(),
                size: p.size,
                fs_type: p.fs_type.clone(),
                placeholder: p.placeholder,
            };
            self.vm_res.pmems.push(pmem);
        }
    }

    pub fn align_pmems(&self, pmems: &[SbPmem]) -> Vec<SbPmem> {
        let mut req_pmems: HashMap<String, SbPmem> = pmems
            .iter()
            .map(|pmem| (pmem.id.clone(), pmem.clone()))
            .collect();

        let mut res_pmems = Vec::new();
        for p in self.vm_res.pmems.iter() {
            if let Some(pmem) = req_pmems.get(&p.id) {
                res_pmems.push(pmem.clone());
                req_pmems.remove(&p.id);
            } else {
                let pmem = SbPmem {
                    placeholder: true,
                    ..Default::default()
                };
                res_pmems.push(pmem);
            }
        }

        for (_, pmem) in req_pmems {
            res_pmems.push(pmem);
        }
        res_pmems
    }

    pub fn eq(&self, o: &Self) -> CResult<()> {
        self.compare_with(o, None).map(|_| ())
    }

    /// Compares snapshot metadata against a restore request.
    /// Any ext4 disk explicitly flagged in `resizable_disks` is permitted to
    /// grow (`o.size >= self.size`), returning the indices that strictly grew;
    /// shrinking and size mismatches on any other disk are rejected.
    pub fn eq_for_restore(&self, o: &Self, resizable_disks: &[bool]) -> CResult<Vec<usize>> {
        self.compare_with(o, Some(resizable_disks))
    }

    fn compare_with(&self, o: &Self, resizable_disks: Option<&[bool]>) -> CResult<Vec<usize>> {
        if self.ch_version != o.ch_version {
            return Err(format!(
                "ch version not eq:{} {}",
                &self.ch_version, &o.ch_version
            ));
        }

        if self.kernel_version != o.kernel_version {
            return Err(format!(
                "kernel version not eq:{} {}",
                &self.kernel_version, &o.kernel_version
            ));
        }

        if self.image_version != o.image_version {
            return Err(format!(
                "image version not eq:{} {}",
                &self.image_version, &o.image_version
            ));
        }

        // Fail only when both sides have agent_version and they differ.
        // Missing agent_version skips the check so old templates can still restore.
        if let (Some(v1), Some(v2)) = (&self.agent_version, &o.agent_version) {
            if v1 != v2 {
                return Err(format!(
                    "agent version not eq:{} {} (refuse silent agent swap on restore)",
                    v1, v2
                ));
            }
        }

        self.vm_res.compare_with(&o.vm_res, resizable_disks)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn base_info() -> SnapshotInfo {
        let mut info = SnapshotInfo::new(2, 1024);
        info.kernel_version = "k1".to_string();
        info.image_version = "img1".to_string();
        info
    }

    #[test]
    fn eq_agent_version_both_some_unequal_fails() {
        let mut a = base_info();
        let mut b = base_info();
        a.agent_version = Some("v1".to_string());
        b.agent_version = Some("v2".to_string());
        let err = a.eq(&b).unwrap_err();
        assert!(err.contains("agent version not eq"), "unexpected: {err}");
    }

    #[test]
    fn eq_agent_version_both_some_equal_passes() {
        let mut a = base_info();
        let mut b = base_info();
        a.agent_version = Some("v1".to_string());
        b.agent_version = Some("v1".to_string());
        a.eq(&b).expect("equal agent_version should pass");
    }

    #[test]
    fn eq_agent_version_self_none_passes() {
        let mut a = base_info();
        let mut b = base_info();
        a.agent_version = None;
        b.agent_version = Some("v1".to_string());
        a.eq(&b).expect("None on self should skip agent check");
    }

    #[test]
    fn eq_agent_version_other_none_passes() {
        let mut a = base_info();
        let mut b = base_info();
        a.agent_version = Some("v1".to_string());
        b.agent_version = None;
        a.eq(&b).expect("None on other should skip agent check");
    }

    #[test]
    fn eq_agent_version_both_none_passes() {
        let mut a = base_info();
        let mut b = base_info();
        a.agent_version = None;
        b.agent_version = None;
        a.eq(&b).expect("both None should skip agent check");
    }

    #[test]
    fn eq_image_version_mismatch_still_fails() {
        let mut a = base_info();
        let mut b = base_info();
        a.agent_version = None;
        b.agent_version = None;
        b.image_version = "img2".to_string();
        let err = a.eq(&b).unwrap_err();
        assert!(err.contains("image version not eq"), "unexpected: {err}");
    }

    #[test]
    fn eq_memory_max_checks_and_preserves_legacy_compat() {
        let mut a = SnapshotInfo::new_with_limits(2, 8, 1024, 4096);
        let mut b = SnapshotInfo::new_with_limits(2, 8, 1024, 4096);
        a.eq(&b).expect("matching limits should pass");

        b.vm_res.memory_max = 8192;
        let err = a.eq(&b).unwrap_err();
        assert!(err.contains("mem max size not eq"), "unexpected: {err}");

        // Legacy metadata with memory_max=0 defaults to its own memory (1024):
        // matches a non-hotplug request (1024) and rejects a mismatched ceiling (4096).
        a.vm_res.memory_max = 0;
        b.vm_res.memory_max = 1024;
        a.eq(&b)
            .expect("legacy metadata without memory_max should match memory");

        b.vm_res.memory_max = 4096;
        let err = a.eq(&b).unwrap_err();
        assert!(err.contains("mem max size not eq"), "unexpected: {err}");
    }

    #[test]
    fn eq_for_restore_allows_resizable_disk_growth_and_rejects_shrink() {
        let mut a = base_info();
        let mut b = base_info();
        a.vm_res.disks = vec![
            Disk {
                fs_type: "ext4".to_string(),
                size: 2 << 30,
            },
            Disk {
                fs_type: "ext4".to_string(),
                size: 1 << 30,
            },
        ];
        b.vm_res.disks = vec![
            Disk {
                fs_type: "ext4".to_string(),
                size: 4 << 30,
            },
            Disk {
                fs_type: "ext4".to_string(),
                size: 1 << 30,
            },
        ];

        // Strict eq still rejects disk growth
        assert!(a.eq(&b).is_err());

        // Explicit resizable flag on disk 0 allows growth and returns index 0
        let resized = a
            .eq_for_restore(&b, &[true, false])
            .expect("explicitly flagged rootfs disk growth should pass");
        assert_eq!(resized, vec![0]);

        // Unflagged masks (empty or all-false) keep strict equality and reject disk 0 growth
        let err = a.eq_for_restore(&b, &[]).unwrap_err();
        assert!(err.contains("disk size not eq"), "unexpected: {err}");
        let err = a.eq_for_restore(&b, &[false, false]).unwrap_err();
        assert!(err.contains("disk size not eq"), "unexpected: {err}");

        // Equal size returns empty resized list
        b.vm_res.disks[0].size = 2 << 30;
        let resized = a
            .eq_for_restore(&b, &[false, false])
            .expect("equal disk size should pass");
        assert!(resized.is_empty());

        // Shrink is always rejected even when disk is marked resizable
        b.vm_res.disks[0].size = 1 << 30;
        let err = a.eq_for_restore(&b, &[true, false]).unwrap_err();
        assert!(err.contains("shrink"), "unexpected: {err}");

        // Growth on unflagged disk 1 is rejected
        b.vm_res.disks[0].size = 2 << 30;
        b.vm_res.disks[1].size = 2 << 30;
        let err = a.eq_for_restore(&b, &[true, false]).unwrap_err();
        assert!(err.contains("disk size not eq"), "unexpected: {err}");

        // Explicit resizable flag on non-zero disk 1 allows growth without guessing index 0
        let resized = a
            .eq_for_restore(&b, &[false, true])
            .expect("explicitly flagged non-zero disk growth should pass");
        assert_eq!(resized, vec![1]);
    }
}

impl Disk {
    fn eq(&self, o: &Self) -> CResult<()> {
        if self.fs_type != o.fs_type {
            return Err(format!(
                "disk fs type not eq, {} {}",
                &self.fs_type, &o.fs_type
            ));
        }
        if self.size != o.size {
            return Err(format!("disk size not eq, {} {}", &self.size, &o.size));
        }
        Ok(())
    }

    fn eq_resizable(&self, o: &Self) -> CResult<bool> {
        if self.fs_type != o.fs_type {
            return Err(format!(
                "disk fs type not eq, {} {}",
                &self.fs_type, &o.fs_type
            ));
        }
        if o.size < self.size {
            return Err(format!(
                "disk size shrink not supported, snapshot {} > request {}",
                self.size, o.size
            ));
        }
        Ok(o.size > self.size)
    }
}

impl VmRes {
    fn compare_with(&self, o: &Self, resizable_disks: Option<&[bool]>) -> CResult<Vec<usize>> {
        if self.cpu != o.cpu {
            return Err(format!("cpu not eq: {} {}", self.cpu, o.cpu));
        }

        if self.cpu_max != o.cpu_max {
            return Err(format!("cpu not eq: {} {}", self.cpu_max, o.cpu_max));
        }

        if self.memory != o.memory {
            return Err(format!("mem size not eq: {} {}", self.memory, o.memory));
        }

        let self_mem_max = if self.memory_max > 0 {
            self.memory_max
        } else {
            self.memory
        };
        let o_mem_max = if o.memory_max > 0 {
            o.memory_max
        } else {
            o.memory
        };
        if self_mem_max != o_mem_max {
            return Err(format!(
                "mem max size not eq: {} {}",
                self_mem_max, o_mem_max
            ));
        }

        if self.disks.len() != o.disks.len() {
            return Err(format!(
                "disks len not eq: {} {}",
                self.disks.len(),
                o.disks.len()
            ));
        }

        let mut resized_disks = Vec::new();
        for (idx, (d, disk)) in self.disks.iter().zip(o.disks.iter()).enumerate() {
            let can_grow = resizable_disks
                .and_then(|flags| flags.get(idx).copied())
                .unwrap_or(false);
            if can_grow && d.fs_type == "ext4" {
                if d.eq_resizable(disk)? {
                    resized_disks.push(idx);
                }
            } else {
                d.eq(disk)?;
            }
        }

        if self.pmems.len() != o.pmems.len() {
            return Err(format!(
                "the size of pmems not eq, object:{} param:{}",
                self.pmems.len(),
                o.pmems.len()
            ));
        }

        for (i, pmem) in self.pmems.iter().enumerate() {
            let req_pmem = &o.pmems[i];
            if req_pmem.placeholder {
                continue;
            }
            if pmem != req_pmem {
                return Err(format!(
                    "the pmem not match, object:{:?} param:{:?}",
                    pmem, req_pmem
                ));
            }
        }
        Ok(resized_disks)
    }
}
