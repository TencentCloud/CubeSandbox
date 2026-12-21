// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use std::collections::HashMap;
use std::time::Duration;

use cube_hypervisor::config::{BackendFsConfig, RateLimiterConfig};
use cube_hypervisor::vm_config::DiskConfig;
use serde::{Deserialize, Serialize};

use super::device::{self, Device, DeviceDisk};
use crate::common::utils::{Utils, DISK_DEVICE_ID_PRE};
use crate::common::CResult;
use crate::common::PRODUCT_CUBEBOX;
use crate::sandbox::disk::{Disk, ANNO_DISK};
use crate::sandbox::net::{Net, ANNO_NET};
use crate::sandbox::pmem::{Pmem, ANNO_PMEM};

pub const ANNO_VM_RES: &str = "cube.vmmres";
pub const ANNO_VMM_FS: &str = "cube.fs";
pub const ANNO_VIRTIOFS: &str = "cube.virtiofs";
/// Per-volume devices. Older shims ignore this key and keep using ANNO_VIRTIOFS.
pub const ANNO_VIRTIOFS_VOLUMES: &str = "cube.virtiofs.volumes";
pub const ANNO_CUBE_VIPS: &str = "cube.net.vips";
pub const ANNO_SNAPSHOT_DISABLE: &str = "cube.snapshot.disable";
pub const ANNO_SNAPSHOT_NOTIFY: &str = "cube.snapshot.healthcheck";
pub const ANNO_VM_KERNEL: &str = "cube.vm.kernel.path";
/// Annotation key used to append extra kernel cmdline parameters.
pub const ANNO_VM_KERNEL_CMDLINE_APPEND: &str = "cube.vm.kernel.cmdline.append";
/// Override path to cube-agent.ext4 (virtio-pmem1).
pub const ANNO_VM_AGENT: &str = "cube.vm.agent.path";
/// Override path to guest OS image (virtio-pmem0).
pub const ANNO_VM_OS_IMAGE: &str = "cube.vm.os-image.path";
pub const ANNO_SNAPSHOT_BASE: &str = "cube.vm.snapshot.base.path";
pub const ANNO_SNAPSHOT_MEMORY_VOL_URL: &str = "cube.vm.snapshot.memory_vol_url";
pub const ANNO_APP_SNAPSHOT_CREATE: &str = "cube.appsnapshot.create";
pub const ANNO_APP_SNAPSHOT_RESTORE: &str = "cube.appsnapshot.restore";
/// Present on CoW pause/resume recreates. Guest virtiofs mounts are already
/// live in restored memory; shim must reconnect host virtiofs devices but must
/// not replay virtio-fs storages to the agent (remount → EBUSY).
pub const ANNO_PAUSE_SNAPSHOT_ID: &str = "cube.master.pause.snapshot.id";
/// Present on create-from-runtime-snapshot (FromSnap). Same guest-mount
/// contract as pause resume: reconnect host virtiofs, do not remount in-guest.
pub const ANNO_RUNTIME_SNAPSHOT_ID: &str = "cube.master.runtime.snapshot.id";

pub const SHARE_CACHE_ALWAYS: u8 = 1;
pub const SHARE_CACHE_NEVER: u8 = 2;

pub use crate::hypervisor::config::{DEFAULT_AGENT_PATH, IMAGE_PATH, VIRTIO_FS_ID, VIRTIO_FS_TAG};

const KERNEL_SCF: &str = "/usr/local/services/cubetoolbox/cube-kernel-scf/vmlinux";

/// Sandbox annotation that raises the shim's default guest-agent ttrpc RPC
/// timeouts. Integer milliseconds; set by Cubelet from the
/// `shim_rpc_timeout_ms` dynamicconf key for hosts where guest init runs
/// slower than the built-in defaults (e.g. nested virtualization, where
/// in-guest cgroup init has been observed at 6.6 s). Absent or `0` keeps the
/// built-in defaults.
pub const ANNO_SHIM_RPC_TIMEOUT_MS: &str = "cube.shim.rpc_timeout_ms";
/// Built-in sandbox-level default guest-agent RPC timeout (3 s). Covers the
/// sandbox context used by reset/stats/signal-style RPCs and the notify
/// waits that inherit its timeout.
pub const DEFAULT_SANDBOX_RPC_TIMEOUT_MS: u64 = 3_000;
/// Built-in container-level default guest-agent RPC timeout (10 s). Covers
/// the container context used by create/start/signal-style RPCs.
pub const DEFAULT_CONTAINER_RPC_TIMEOUT_MS: u64 = 10_000;
/// Accepted range for [`ANNO_SHIM_RPC_TIMEOUT_MS`] when non-zero. Values
/// outside are rejected so a typo fails sandbox creation with a clear error
/// instead of silently mis-timing every guest RPC.
pub const MIN_RPC_TIMEOUT_MS: u64 = 1_000;
pub const MAX_RPC_TIMEOUT_MS: u64 = 600_000;

#[derive(Clone)]
pub struct Config {
    pub net: Net,
    pub disk: Vec<Disk>,
    pub disk_path_map: HashMap<String, u32>,
    pub pmem: Vec<Pmem>,
    pub pmem_path_map: HashMap<String, u32>,
    pub vm_res: VmResource,
    pub kernel: String,
    pub agent_path: String,
    pub os_image_path: String,
    pub snapshot_base: String,
    pub snapshot_memory_vol_url: Option<String>,
    pub fs: Option<Fs>,
    pub virtiofs: Vec<VirtioFs>,
    pub vips: String,
    pub product: String,
    pub snapshot: bool,
    pub vfio_nets: Vec<Device>,
    pub vfio_disks: Vec<DeviceDisk>,
    pub vfio_disk_path_map: HashMap<String, u32>,
    pub notify_snapshot_ret: bool,
    pub app_snapshot_create: bool,
    pub app_snapshot_restore: bool,
    pub use_passfd_io: bool,
    /// Extra kernel cmdline parameters injected through annotations.
    pub extra_kernel_params: Vec<String>,
    /// [`ANNO_SHIM_RPC_TIMEOUT_MS`] value in milliseconds; `0` keeps the
    /// built-in defaults. See [`Config::sandbox_rpc_timeout`] and
    /// [`Config::container_rpc_timeout`] for the effective values.
    pub rpc_timeout_ms: u64,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            net: Net::default(),
            disk: Vec::new(),
            disk_path_map: HashMap::new(),
            pmem: Vec::new(),
            pmem_path_map: HashMap::new(),
            vm_res: VmResource::default(),
            kernel: KERNEL_SCF.to_string(),
            agent_path: DEFAULT_AGENT_PATH.to_string(),
            os_image_path: IMAGE_PATH.to_string(),
            snapshot_base: String::new(),
            snapshot_memory_vol_url: None,
            fs: None,
            virtiofs: Vec::new(),
            vips: String::new(),
            product: String::new(),
            snapshot: false,
            vfio_nets: Vec::new(),
            vfio_disks: Vec::new(),
            vfio_disk_path_map: HashMap::new(),
            notify_snapshot_ret: false,
            app_snapshot_create: false,
            app_snapshot_restore: false,
            use_passfd_io: false,
            extra_kernel_params: Vec::new(),
            rpc_timeout_ms: 0,
        }
    }
}

impl Config {
    pub fn new(annotation: &Option<HashMap<String, String>>) -> CResult<Self> {
        if annotation.is_none() {
            return Err("Spec.annotation is None".to_string());
        }
        let anno = annotation.as_ref().unwrap();

        let net = {
            if let Some(opt_net) = anno.get(ANNO_NET) {
                Utils::anno_to_obj::<Net>(opt_net)?
            } else {
                Net::default()
            }
        };
        let mut disk_path_map: HashMap<String, u32> = HashMap::new();
        let mut vfio_disk_path_map: HashMap<String, u32> = HashMap::new();
        let mut disk = Vec::new();
        if let Some(opt_disk) = anno.get(ANNO_DISK) {
            disk = Utils::anno_to_obj::<Vec<Disk>>(opt_disk)?;
            for (i, d) in disk.iter().enumerate() {
                disk_path_map.insert(d.path.clone(), i as u32);
            }
        }

        let mut pmem_path_map: HashMap<String, u32> = HashMap::new();
        let mut pmem = Vec::new();
        if let Some(opt_pmem) = anno.get(ANNO_PMEM) {
            pmem = Utils::anno_to_obj::<Vec<Pmem>>(opt_pmem)?;

            for (i, p) in pmem.iter().enumerate() {
                pmem_path_map.insert(p.file.clone(), i as u32);
            }
        }

        let vm_res = {
            if let Some(opt_vm_res) = anno.get(ANNO_VM_RES) {
                Utils::anno_to_obj::<VmResource>(opt_vm_res)?
            } else {
                return Err("Not found annotation:cube.vmmres".to_string());
            }
        };

        let prod = PRODUCT_CUBEBOX.to_string();
        let mut kernel = KERNEL_SCF.to_string();
        let mut agent_path = DEFAULT_AGENT_PATH.to_string();
        let mut os_image_path = IMAGE_PATH.to_string();

        if let Some(kernel_path) = anno.get(ANNO_VM_KERNEL) {
            kernel = kernel_path.clone();
        }
        if let Some(path) = anno.get(ANNO_VM_AGENT) {
            agent_path = path.clone();
        }
        if let Some(path) = anno.get(ANNO_VM_OS_IMAGE) {
            os_image_path = path.clone();
        }

        let snapshot_base = Utils::get_snapshot_base_dir(
            anno.get(ANNO_SNAPSHOT_BASE).map(|x| x.as_str()),
            prod.as_str(),
        );
        let snapshot_memory_vol_url = anno
            .get(ANNO_SNAPSHOT_MEMORY_VOL_URL)
            .map(|x| x.trim().to_string())
            .filter(|x| !x.is_empty());

        let fs = {
            if let Some(opt_fs) = anno.get(ANNO_VMM_FS) {
                let fs = Utils::anno_to_obj::<Fs>(opt_fs)?;
                Some(fs)
            } else {
                None
            }
        };

        // Opt-in only: cubelet must set cube.use_passfd_io=true. Missing or
        // any other value keeps the legacy RPC log-forward path.
        let use_passfd_io = anno
            .get("cube.use_passfd_io")
            .map(|v| v.eq_ignore_ascii_case("true"))
            .unwrap_or(false);

        let rpc_timeout_ms = parse_rpc_timeout_ms(anno)?;

        let mut cube_vips = String::new();
        if let Some(v) = anno.get(ANNO_CUBE_VIPS) {
            cube_vips = v.clone();
        }

        let mut vfio_nets = Vec::new();
        if let Some(net) = anno.get(device::ANNO_VFIO_NET) {
            vfio_nets = Utils::anno_to_obj::<Vec<Device>>(net)?;
        }

        let mut vfio_disks = Vec::new();
        if let Some(disk) = anno.get(device::ANNO_VFIO_DISK) {
            vfio_disks = Utils::anno_to_obj::<Vec<DeviceDisk>>(disk)?;
            for (i, d) in vfio_disks.iter().enumerate() {
                vfio_disk_path_map.insert(d.sysfs_dev.clone(), i as u32);
            }
        }

        let mut notify_snapshot_ret = false;
        if anno.get(ANNO_SNAPSHOT_NOTIFY).is_some() {
            notify_snapshot_ret = true;
        }

        let mut app_snapshot_create = false;
        if anno.get(ANNO_APP_SNAPSHOT_CREATE).is_some() {
            app_snapshot_create = true;
        }

        let mut app_snapshot_restore = false;
        if anno.get(ANNO_APP_SNAPSHOT_RESTORE).is_some() {
            app_snapshot_restore = true;
        }

        if app_snapshot_restore && app_snapshot_create {
            return Err(format!(
                "{} conflicts with {}",
                ANNO_APP_SNAPSHOT_RESTORE, ANNO_APP_SNAPSHOT_CREATE
            ));
        }

        // New Cubelet sends cube.virtiofs.volumes. An older Cubelet sends
        // virtio_ro/virtio_rw; those channels are expanded into one device per
        // directory. This shim does not create virtio_rw.
        let virtiofs = super::virtiofs_tag::load_virtiofs_devices(
            anno.get(ANNO_VIRTIOFS_VOLUMES).map(String::as_str),
            anno.get(ANNO_VIRTIOFS).map(String::as_str),
            anno.get(crate::container::rootfs::ANNOTATION_K_ROOTFS_INFO)
                .map(String::as_str),
            anno.get("cube.propagation.exec.mounts").map(String::as_str),
        )?;
        let extra_kernel_params = if let Some(params) = anno.get(ANNO_VM_KERNEL_CMDLINE_APPEND) {
            let params_vec = Utils::anno_to_obj::<Vec<String>>(params)?;
            params_vec
                .into_iter()
                .filter_map(|param| {
                    let trimmed = param.trim();
                    if trimmed.is_empty() {
                        None
                    } else {
                        Some(trimmed.to_string())
                    }
                })
                .collect()
        } else {
            Vec::new()
        };

        let c = Config {
            net,
            disk,
            disk_path_map,
            pmem,
            pmem_path_map,
            vm_res,
            kernel,
            agent_path,
            os_image_path,
            snapshot_base,
            snapshot_memory_vol_url,
            fs,
            virtiofs,
            vips: cube_vips,
            product: prod,
            snapshot: false,
            vfio_nets,
            vfio_disks,
            vfio_disk_path_map,
            notify_snapshot_ret,
            app_snapshot_create,
            app_snapshot_restore,
            use_passfd_io,
            extra_kernel_params,
            rpc_timeout_ms,
        };
        Ok(c)
    }

    /// Applies disk path and rate-limiter overrides from a successful VM
    /// restore, matching disks by their hypervisor ID (`disk-<index>`) and
    /// rebuilding `disk_path_map` so stale pre-rollback paths are removed.
    pub fn apply_restored_disks(&mut self, restored_disks: &[DiskConfig]) {
        let mut paths_by_id: HashMap<&str, &str> = HashMap::new();
        let mut limiters_by_id: HashMap<&str, RateLimiterConfig> = HashMap::new();
        for cfg in restored_disks {
            let Some(id) = cfg.id.as_deref() else {
                continue;
            };
            if let Some(path) = cfg.path.as_deref().and_then(|p| p.to_str()) {
                paths_by_id.insert(id, path);
            }
            if let Some(limiter) = cfg.rate_limiter_config {
                limiters_by_id.insert(id, limiter);
            }
        }
        if paths_by_id.is_empty() && limiters_by_id.is_empty() {
            return;
        }

        let mut path_changed = false;
        for (i, d) in self.disk.iter_mut().enumerate() {
            let id = format!("{}-{}", DISK_DEVICE_ID_PRE, i);
            if let Some(new_path) = paths_by_id.get(id.as_str()) {
                if d.path != *new_path {
                    d.path = (*new_path).to_string();
                    path_changed = true;
                }
            }
            if let Some(limiter) = limiters_by_id.get(id.as_str()) {
                d.rate_limiter_config = Some(*limiter);
            }
        }

        if path_changed {
            self.disk_path_map = self
                .disk
                .iter()
                .enumerate()
                .map(|(i, d)| (d.path.clone(), i as u32))
                .collect();
        }
    }

    /// Effective sandbox-level default guest-agent RPC timeout: the built-in
    /// 3 s default, raised to [`ANNO_SHIM_RPC_TIMEOUT_MS`] when configured
    /// larger. The annotation never lowers a built-in default.
    pub fn sandbox_rpc_timeout(&self) -> Duration {
        self.raised_rpc_timeout(DEFAULT_SANDBOX_RPC_TIMEOUT_MS)
    }

    /// Effective container-level default guest-agent RPC timeout: the
    /// built-in 10 s default, raised to [`ANNO_SHIM_RPC_TIMEOUT_MS`] when
    /// configured larger. The annotation never lowers a built-in default.
    pub fn container_rpc_timeout(&self) -> Duration {
        self.raised_rpc_timeout(DEFAULT_CONTAINER_RPC_TIMEOUT_MS)
    }

    fn raised_rpc_timeout(&self, default_ms: u64) -> Duration {
        Duration::from_millis(default_ms.max(self.rpc_timeout_ms))
    }

    /// True only when [`ANNO_SHIM_RPC_TIMEOUT_MS`] actually raises the
    /// built-in sandbox default (> 3 s). Values that raise neither default
    /// (<= 3000 ms) keep the default reconnect deadline and raise no log.
    pub fn sandbox_rpc_timeout_raised(&self) -> bool {
        self.rpc_timeout_ms > DEFAULT_SANDBOX_RPC_TIMEOUT_MS
    }
}

fn parse_rpc_timeout_ms(anno: &HashMap<String, String>) -> CResult<u64> {
    let Some(raw) = anno.get(ANNO_SHIM_RPC_TIMEOUT_MS) else {
        return Ok(0);
    };
    let raw = raw.trim();
    if raw.is_empty() {
        return Ok(0);
    }
    let ms: u64 = raw.parse().map_err(|_| {
        format!(
            "invalid {}:{}, expect integer milliseconds",
            ANNO_SHIM_RPC_TIMEOUT_MS, raw
        )
    })?;
    if ms != 0 && !(MIN_RPC_TIMEOUT_MS..=MAX_RPC_TIMEOUT_MS).contains(&ms) {
        return Err(format!(
            "{} {} out of range {}..={} (ms); 0 keeps the built-in default",
            ANNO_SHIM_RPC_TIMEOUT_MS, ms, MIN_RPC_TIMEOUT_MS, MAX_RPC_TIMEOUT_MS
        ));
    }
    Ok(ms)
}

#[derive(Clone, Debug, Serialize, Deserialize, Default)]
pub struct VmResource {
    #[serde(default)]
    pub cpu: u32,
    #[serde(default)]
    pub memory: u64,
    #[serde(default)]
    pub preserve_memory: u64,
    #[serde(default)]
    pub snap_memory: u64,
    #[serde(default)]
    pub max_cpu: u32,
    #[serde(default)]
    pub max_memory: u64,
    #[serde(default)]
    pub snap_cpu: u32,
}

impl VmResource {
    pub fn effective_snap_cpu(&self) -> u32 {
        if self.snap_cpu > 0 {
            self.snap_cpu
        } else {
            self.cpu
        }
    }

    pub fn effective_snap_memory(&self) -> u64 {
        if self.snap_memory > 0 {
            self.snap_memory
        } else {
            self.memory
        }
    }

    pub fn effective_max_cpu(&self) -> u32 {
        if self.max_cpu > 0 {
            self.max_cpu
        } else {
            self.cpu.max(self.effective_snap_cpu())
        }
    }

    pub fn effective_max_memory(&self) -> u64 {
        if self.max_memory > 0 {
            self.max_memory
        } else {
            self.memory.max(self.effective_snap_memory())
        }
    }

    pub fn needs_resize(&self) -> bool {
        self.cpu > self.effective_snap_cpu() || self.memory > self.effective_snap_memory()
    }

    pub fn has_hotplug_limits(&self) -> bool {
        self.effective_max_cpu() > self.effective_snap_cpu()
            || self.effective_max_memory() > self.effective_snap_memory()
    }

    /// Rejects dynamic CPU/memory hotplug limits or post-restore resize on
    /// non-x86_64 hosts, where Cloud Hypervisor direct-kernel boot does not
    /// support ACPI CPU/memory hotplug.
    pub fn validate_arch_support(&self, arch: &str) -> CResult<()> {
        if arch == "x86_64" || (!self.needs_resize() && !self.has_hotplug_limits()) {
            return Ok(());
        }
        Err(format!(
            "dynamic VM CPU/memory hotplug resize is only supported on x86_64/amd64 hosts (current arch: {})",
            arch
        )
        .into())
    }

    pub fn validate_host_arch(&self) -> CResult<()> {
        self.validate_arch_support(std::env::consts::ARCH)
    }
}

#[derive(Clone, Debug, Serialize, Deserialize, Default)]
pub struct Fs {
    pub backendfs_config: Option<BackendFsConfig>,
    #[serde(default)]
    pub rate_limiter_config: Option<RateLimiterConfig>,
}

#[derive(Clone, Debug, Serialize, Deserialize, Default)]
pub struct VirtioFsMount {
    pub container_path: String,
    #[serde(default)]
    pub read_only: bool,
}

#[derive(Clone, Debug, Serialize, Deserialize, Default)]
pub struct VirtioFs {
    pub id: String,
    /// Legacy channel mount (`virtio_ro` / `virtio_rw`). Empty for a per-volume
    /// device, which is mounted by tag under `/run/virtiofs/<id>`.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub propagation_mount_name: String,
    /// Set by the shim after a hot-add. Cubelet does not send it. Empty means
    /// mount by tag.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub pci_bdf: String,
    pub backendfs_config: Option<BackendFsConfig>,
    /// Present only when filesystem QoS is set. Absent means no limiter.
    #[serde(default)]
    pub rate_limiter_config: Option<RateLimiterConfig>,
    /// Container paths this device is mounted at. Empty when the guest memory
    /// already has the mount and the shim only reconnects the host backend.
    #[serde(default)]
    pub mounts: Vec<VirtioFsMount>,
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use crate::common::utils::Utils;
    use crate::common::PRODUCT_CUBEBOX;
    use crate::sandbox::config::Config;
    use crate::sandbox::config::ANNO_SHIM_RPC_TIMEOUT_MS;
    use crate::sandbox::config::ANNO_SNAPSHOT_BASE;
    use crate::sandbox::config::ANNO_SNAPSHOT_MEMORY_VOL_URL;
    use crate::sandbox::config::ANNO_VM_AGENT;
    use crate::sandbox::config::ANNO_VM_KERNEL;
    use crate::sandbox::config::ANNO_VM_KERNEL_CMDLINE_APPEND;
    use crate::sandbox::config::ANNO_VM_OS_IMAGE;
    use crate::sandbox::config::ANNO_VM_RES;
    use crate::sandbox::config::DEFAULT_AGENT_PATH;
    use crate::sandbox::config::IMAGE_PATH;
    use crate::sandbox::config::KERNEL_SCF;

    #[test]
    fn utils_config_new() {
        let ret = Config::new(&None);
        assert!(ret.is_err());

        let mut annotations = HashMap::<String, String>::new();

        // res
        let res = r#"{"cpu": 1, "memory": 2048, "preserve_memory": 2048, "snap_memory": 2048}"#;
        annotations.insert(ANNO_VM_RES.to_string(), res.to_string());
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();

        assert_eq!(config.vm_res.cpu, 1);
        assert_eq!(config.vm_res.memory, 2048);
        assert_eq!(config.vm_res.preserve_memory, 2048);
        assert_eq!(config.vm_res.snap_memory, 2048);

        // product,kernel,snapshot base dir (always CUBEBOX)
        assert_eq!(config.product, PRODUCT_CUBEBOX);
        assert_eq!(config.kernel, KERNEL_SCF);
        assert_eq!(config.agent_path, DEFAULT_AGENT_PATH);
        assert_eq!(config.os_image_path, IMAGE_PATH);
        assert_eq!(
            config.snapshot_base,
            Utils::get_snapshot_base_dir(None, PRODUCT_CUBEBOX)
        );
        assert_eq!(config.snapshot_memory_vol_url, None);

        annotations.insert(ANNO_SNAPSHOT_BASE.to_string(), "/1/2/3".to_string());
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.product, PRODUCT_CUBEBOX);
        assert_eq!(
            config.snapshot_base,
            Utils::get_snapshot_base_dir(Some("/1/2/3"), PRODUCT_CUBEBOX)
        );

        annotations.insert(
            ANNO_SNAPSHOT_MEMORY_VOL_URL.to_string(),
            "file:///dev/dm-29".to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(
            config.snapshot_memory_vol_url,
            Some("file:///dev/dm-29".to_string())
        );

        //vm kernel path
        annotations.insert(ANNO_VM_KERNEL.to_string(), "/1/2/3".to_string());
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.kernel, "/1/2/3".to_string());

        // default agent/image paths
        assert_eq!(config.agent_path, DEFAULT_AGENT_PATH);
        assert_eq!(config.os_image_path, IMAGE_PATH);

        annotations.insert(ANNO_VM_AGENT.to_string(), "/agent/path".to_string());
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.agent_path, "/agent/path".to_string());

        annotations.insert(ANNO_VM_OS_IMAGE.to_string(), "/os/image".to_string());
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.os_image_path, "/os/image".to_string());

        let extra_cmdlines = r#"["foo=bar","  second=2  ",""]"#;
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            extra_cmdlines.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(
            config.extra_kernel_params,
            vec!["foo=bar".to_string(), "second=2".to_string()]
        );
    }

    #[test]
    fn test_extra_kernel_params() {
        let mut annotations = HashMap::<String, String>::new();
        let res = r#"{"cpu": 1, "memory": 2048, "preserve_memory": 2048, "snap_memory": 2048}"#;
        annotations.insert(ANNO_VM_RES.to_string(), res.to_string());

        // Test 1: No annotation - should default to empty vec
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.extra_kernel_params, Vec::<String>::new());

        // Test 2: Empty array
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"[]"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.extra_kernel_params, Vec::<String>::new());

        // Test 3: Array with only empty strings
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"["", "  ", "\t"]"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.extra_kernel_params, Vec::<String>::new());

        // Test 4: Array with normal params
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"["param1=value1", "param2=value2"]"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(
            config.extra_kernel_params,
            vec!["param1=value1".to_string(), "param2=value2".to_string()]
        );

        // Test 5: Array with params that have leading/trailing whitespace
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"["  param1=value1  ", "  param2=value2", "param3=value3  "]"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(
            config.extra_kernel_params,
            vec![
                "param1=value1".to_string(),
                "param2=value2".to_string(),
                "param3=value3".to_string()
            ]
        );

        // Test 6: Mixed valid and empty/whitespace params
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"["valid1=value1", "", "  valid2=value2  ", "   ", "valid3=value3"]"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(
            config.extra_kernel_params,
            vec![
                "valid1=value1".to_string(),
                "valid2=value2".to_string(),
                "valid3=value3".to_string()
            ]
        );

        // Test 7: Invalid JSON - should error
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"["invalid json"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_err());

        // Test 8: Single param with whitespace
        annotations.insert(
            ANNO_VM_KERNEL_CMDLINE_APPEND.to_string(),
            r#"["  single=param  "]"#.to_string(),
        );
        let ret = Config::new(&Some(annotations.clone()));
        assert!(ret.is_ok());
        let config = ret.unwrap();
        assert_eq!(config.extra_kernel_params, vec!["single=param".to_string()]);
    }

    #[test]
    fn passfd_io_is_opt_in() {
        let mut annotations = HashMap::<String, String>::new();
        let res = r#"{"cpu": 1, "memory": 2048, "preserve_memory": 2048, "snap_memory": 2048}"#;
        annotations.insert(ANNO_VM_RES.to_string(), res.to_string());

        let config = Config::new(&Some(annotations.clone())).unwrap();
        assert!(
            !config.use_passfd_io,
            "missing annotation must keep the legacy log-forward path"
        );

        annotations.insert("cube.use_passfd_io".to_string(), "true".to_string());
        assert!(
            Config::new(&Some(annotations.clone()))
                .unwrap()
                .use_passfd_io
        );

        annotations.insert("cube.use_passfd_io".to_string(), "TRUE".to_string());
        assert!(
            Config::new(&Some(annotations.clone()))
                .unwrap()
                .use_passfd_io
        );

        annotations.insert("cube.use_passfd_io".to_string(), "false".to_string());
        assert!(
            !Config::new(&Some(annotations.clone()))
                .unwrap()
                .use_passfd_io
        );

        annotations.insert("cube.use_passfd_io".to_string(), "1".to_string());
        assert!(
            !Config::new(&Some(annotations.clone()))
                .unwrap()
                .use_passfd_io
        );
    }

    #[test]
    fn shim_rpc_timeout_annotation() {
        let mut annotations = HashMap::<String, String>::new();
        let res = r#"{"cpu": 1, "memory": 2048, "preserve_memory": 2048, "snap_memory": 2048}"#;
        annotations.insert(ANNO_VM_RES.to_string(), res.to_string());

        let config = Config::new(&Some(annotations.clone())).unwrap();
        assert_eq!(config.rpc_timeout_ms, 0);
        assert!(!config.sandbox_rpc_timeout_raised());
        assert_eq!(
            config.sandbox_rpc_timeout(),
            std::time::Duration::from_secs(3)
        );
        assert_eq!(
            config.container_rpc_timeout(),
            std::time::Duration::from_secs(10)
        );

        // Raise both defaults above the annotation.
        annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), "30000".to_string());
        let config = Config::new(&Some(annotations.clone())).unwrap();
        assert_eq!(config.rpc_timeout_ms, 30_000);
        assert!(config.sandbox_rpc_timeout_raised());
        assert_eq!(
            config.sandbox_rpc_timeout(),
            std::time::Duration::from_secs(30)
        );
        assert_eq!(
            config.container_rpc_timeout(),
            std::time::Duration::from_secs(30)
        );

        // Values below a built-in default never lower it.
        annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), "5000".to_string());
        let config = Config::new(&Some(annotations.clone())).unwrap();
        assert!(config.sandbox_rpc_timeout_raised());
        assert_eq!(
            config.sandbox_rpc_timeout(),
            std::time::Duration::from_secs(5)
        );
        assert_eq!(
            config.container_rpc_timeout(),
            std::time::Duration::from_secs(10)
        );

        // Sub-default values (1000..=3000 ms) raise neither default and
        // therefore have no reconnect-deadline or logging side effects.
        for sub_default in ["1000", "2999", "3000"] {
            annotations.insert(
                ANNO_SHIM_RPC_TIMEOUT_MS.to_string(),
                sub_default.to_string(),
            );
            let config = Config::new(&Some(annotations.clone())).unwrap();
            assert!(!config.sandbox_rpc_timeout_raised());
            assert_eq!(
                config.sandbox_rpc_timeout(),
                std::time::Duration::from_secs(3)
            );
            assert_eq!(
                config.container_rpc_timeout(),
                std::time::Duration::from_secs(10)
            );
        }

        // The first value above the sandbox default counts as a raise.
        annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), "3001".to_string());
        let config = Config::new(&Some(annotations.clone())).unwrap();
        assert!(config.sandbox_rpc_timeout_raised());
        assert_eq!(
            config.sandbox_rpc_timeout(),
            std::time::Duration::from_millis(3001)
        );

        // "0" and empty keep the defaults.
        for disabled in ["0", "  "] {
            annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), disabled.to_string());
            let config = Config::new(&Some(annotations.clone())).unwrap();
            assert_eq!(config.rpc_timeout_ms, 0);
            assert!(!config.sandbox_rpc_timeout_raised());
            assert_eq!(
                config.container_rpc_timeout(),
                std::time::Duration::from_secs(10)
            );
        }

        // Whitespace around the number is accepted.
        annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), " 15000 ".to_string());
        let config = Config::new(&Some(annotations.clone())).unwrap();
        assert_eq!(config.rpc_timeout_ms, 15_000);

        // Boundary values are accepted.
        annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), "1000".to_string());
        assert!(Config::new(&Some(annotations.clone())).is_ok());
        annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), "600000".to_string());
        assert!(Config::new(&Some(annotations.clone())).is_ok());

        // Unparsable and out-of-range values fail loudly.
        for bad in ["abc", "-1", "999", "600001"] {
            annotations.insert(ANNO_SHIM_RPC_TIMEOUT_MS.to_string(), bad.to_string());
            let ret = Config::new(&Some(annotations.clone()));
            assert!(ret.is_err(), "value {} must be rejected", bad);
        }
    }

    #[test]
    fn test_vm_resource_resize_helpers() {
        let base = super::VmResource {
            cpu: 2,
            memory: 1024,
            snap_memory: 1024,
            ..Default::default()
        };
        assert_eq!(base.effective_snap_cpu(), 2);
        assert_eq!(base.effective_max_cpu(), 2);
        assert_eq!(base.effective_max_memory(), 1024);
        assert!(!base.needs_resize());

        let resized = super::VmResource {
            cpu: 4,
            memory: 2048,
            snap_cpu: 2,
            snap_memory: 1024,
            max_cpu: 8,
            max_memory: 4096,
            ..Default::default()
        };
        assert_eq!(resized.effective_snap_cpu(), 2);
        assert_eq!(resized.effective_snap_memory(), 1024);
        assert_eq!(resized.effective_max_cpu(), 8);
        assert_eq!(resized.effective_max_memory(), 4096);
        assert!(resized.needs_resize());
        assert!(resized.has_hotplug_limits());

        // Explicit max_cpu/max_memory values are preserved verbatim (not silently raised).
        let explicit = super::VmResource {
            cpu: 4,
            memory: 2048,
            max_cpu: 2,
            max_memory: 1024,
            ..Default::default()
        };
        assert_eq!(explicit.effective_max_cpu(), 2);
        assert_eq!(explicit.effective_max_memory(), 1024);
    }

    #[test]
    fn test_vm_resource_validate_arch_support() {
        let cold_base = super::VmResource {
            cpu: 2,
            memory: 1024,
            ..Default::default()
        };
        assert!(!cold_base.needs_resize());
        assert!(!cold_base.has_hotplug_limits());
        assert!(cold_base.validate_arch_support("aarch64").is_ok());

        let with_max = super::VmResource {
            cpu: 2,
            memory: 1024,
            snap_memory: 1024,
            max_cpu: 8,
            max_memory: 4096,
            ..Default::default()
        };
        assert!(with_max.validate_arch_support("x86_64").is_ok());
        assert!(with_max.validate_arch_support("aarch64").is_err());

        let with_resize = super::VmResource {
            cpu: 4,
            memory: 2048,
            snap_cpu: 2,
            snap_memory: 1024,
            max_cpu: 8,
            max_memory: 4096,
            ..Default::default()
        };
        assert!(with_resize.validate_arch_support("x86_64").is_ok());
        assert!(with_resize.validate_arch_support("aarch64").is_err());
    }

    #[test]
    fn apply_restored_disks_matches_by_id_and_rebuilds_map() {
        use cube_hypervisor::config::{RateLimiterConfig, TokenBucketConfig};
        use cube_hypervisor::vm_config::DiskConfig;
        use std::path::PathBuf;

        let mut annotations = HashMap::<String, String>::new();
        annotations.insert(
            ANNO_VM_RES.to_string(),
            r#"{"cpu": 1, "memory": 2048, "preserve_memory": 2048, "snap_memory": 2048}"#
                .to_string(),
        );
        annotations.insert(
            crate::sandbox::disk::ANNO_DISK.to_string(),
            r#"[
                {"path":"/dev/data-0","source_dir":"data","fs_type":"ext4","size":1024},
                {"path":"/dev/rootfs-gen1","source_dir":"root","fs_type":"ext4","size":4096},
                {"path":"/dev/scratch-2","source_dir":"tmp","fs_type":"xfs","size":2048}
            ]"#
            .to_string(),
        );

        let mut config = Config::new(&Some(annotations)).unwrap();
        assert_eq!(config.disk_path_map.get("/dev/data-0"), Some(&0));
        assert_eq!(config.disk_path_map.get("/dev/rootfs-gen1"), Some(&1));
        assert_eq!(config.disk_path_map.get("/dev/scratch-2"), Some(&2));

        let new_limiter = RateLimiterConfig {
            bandwidth: Some(TokenBucketConfig {
                size: 1024,
                one_time_burst: None,
                refill_time: 100,
            }),
            ops: None,
        };

        // Out-of-order partial override with unknown/incomplete entries ignored.
        config.apply_restored_disks(&[
            DiskConfig {
                id: Some("disk-99".to_string()),
                path: Some(PathBuf::from("/dev/unknown")),
                ..Default::default()
            },
            DiskConfig {
                id: None,
                path: Some(PathBuf::from("/dev/no-id")),
                ..Default::default()
            },
            DiskConfig {
                id: Some("disk-1".to_string()),
                path: Some(PathBuf::from("/dev/rootfs-gen2")),
                rate_limiter_config: Some(new_limiter),
                ..Default::default()
            },
            DiskConfig {
                id: Some("disk-0".to_string()),
                path: None,
                ..Default::default()
            },
        ]);

        // Unreplaced disks and other attributes are preserved.
        assert_eq!(config.disk[0].path, "/dev/data-0");
        assert_eq!(config.disk[0].source_dir, "data");
        assert_eq!(config.disk[1].path, "/dev/rootfs-gen2");
        assert_eq!(config.disk[1].source_dir, "root");
        assert_eq!(config.disk[1].fs_type, "ext4");
        assert_eq!(config.disk[1].size, 4096);
        assert_eq!(config.disk[1].rate_limiter_config, Some(new_limiter));
        assert_eq!(config.disk[2].path, "/dev/scratch-2");

        // Stale pre-rollback path is cleared; new path resolves to the same index.
        assert_eq!(config.disk_path_map.len(), 3);
        assert_eq!(config.disk_path_map.get("/dev/rootfs-gen1"), None);
        assert_eq!(config.disk_path_map.get("/dev/data-0"), Some(&0));
        assert_eq!(config.disk_path_map.get("/dev/rootfs-gen2"), Some(&1));
        assert_eq!(config.disk_path_map.get("/dev/scratch-2"), Some(&2));

        // Consecutive rollback replaces gen2 with gen3 and clears gen2.
        config.apply_restored_disks(&[DiskConfig {
            id: Some("disk-1".to_string()),
            path: Some(PathBuf::from("/dev/rootfs-gen3")),
            ..Default::default()
        }]);
        assert_eq!(config.disk[1].path, "/dev/rootfs-gen3");
        assert_eq!(config.disk_path_map.get("/dev/rootfs-gen2"), None);
        assert_eq!(config.disk_path_map.get("/dev/rootfs-gen3"), Some(&1));
    }
}
