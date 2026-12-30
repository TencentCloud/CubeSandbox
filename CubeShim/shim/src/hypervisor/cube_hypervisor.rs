// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use crate::common::CResult;
use crate::hypervisor::config::{HypConfig, VmConfig};
use crate::infof;
use crate::log::stat_defer::StatDefer;
use crate::log::{stat_defer, Log};
use cube_hypervisor::config::RestoreConfig;
use cube_hypervisor::vm_config::{DeviceConfig, FsConfig};
use cube_hypervisor::{
    self, config, vmm_config, ApiRequest, ApiResponsePayload, SnapshotConfig, SnapshotType,
    VmRemoveDeviceData, VmResizeData,
};
use std::sync::mpsc::{channel, Receiver};
use std::time::Duration;
use std::{fmt, sync::Arc};
use tokio::sync::Mutex;

pub use cube_hypervisor::NotifyEvent;

use super::config::PciDeviceInfo;

const CALLE_ACTION_ADD_DEV_PRE: &str = "AddDevice";

#[derive(Debug, PartialEq, Eq, Clone)]
enum HypStatus {
    Init,
    Launched,
    Running,
}
impl fmt::Display for HypStatus {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        match *self {
            HypStatus::Init => write!(f, "init"),
            HypStatus::Launched => write!(f, "launched"),
            HypStatus::Running => write!(f, "running"),
        }
    }
}

#[derive(Clone)]
pub struct CubeHypervisor {
    status: HypStatus,
    config: HypConfig,
    ch: Option<Arc<Mutex<cube_hypervisor::VmmInstance>>>,
    ev_receiver: Option<Arc<Mutex<Receiver<NotifyEvent>>>>,
    log: Log,
}

impl CubeHypervisor {
    pub fn new(config: HypConfig, log: Log) -> Self {
        CubeHypervisor {
            status: HypStatus::Init,
            ch: None,
            config: config.clone(),
            ev_receiver: None,
            log,
        }
    }

    fn status_err(&self, s: String) -> String {
        format!("{}, status: {}", s, self.status)
    }
    fn new_stat(&self, callee_act: String) -> StatDefer {
        stat_defer::StatDefer::new(
            self.config.sandbox_id.clone(),
            stat_defer::CALLEE_CH.to_string(),
            stat_defer::ACT_CREATE.to_string(),
            callee_act,
            self.log.clone(),
        )
    }
    pub async fn launch_vmm(&mut self) -> CResult<()> {
        if let Some(_ch) = &self.ch {
            return Err(self.status_err("oops: ch is not None".to_string()));
        }
        cube_hypervisor::set_runtime_seccomp_rules(vec![
            #[cfg(target_arch = "x86_64")]
            (libc::SYS_mkdir, vec![]),
            #[cfg(target_arch = "aarch64")]
            (libc::SYS_mkdirat, vec![]),
            (libc::SYS_getsockopt, vec![]),
            (libc::SYS_setsockopt, vec![]),
            (libc::SYS_faccessat2, vec![]),
        ]);
        let mut vmm_config = self.config.to_vmm_config();
        let (sender, receiver) = channel::<NotifyEvent>();
        let notifier = vmm_config::EventNotifyConfig { notifier: sender };
        vmm_config.event_notifier = Some(notifier);
        self.ev_receiver = Some(Arc::new(Mutex::new(receiver)));

        let mut stat = self.new_stat(stat_defer::CALLEE_ACT_LAUNCH_VMM.to_string());

        let ch: cube_hypervisor::VmmInstance = cube_hypervisor::VmmInstance::new(vmm_config)
            .map_err(|e| self.status_err(format!("New vmm instance failed:{}", e)))?;
        self.ch = Some(Arc::new(Mutex::new(ch)));
        self.status = HypStatus::Launched;
        stat.set_ok();
        Ok(())
    }

    pub async fn ping_vmm(&self, _timeout_ms: u64) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let _ = ch
            .send_request(ApiRequest::VmmPing)
            .map_err(|e| format!("Ping Vmm failed:{}", e))?
            .map_err(|e| format!("Ping Vmm failed:{}", e))?;
        Ok(())
    }

    pub async fn create_vm(&self, config: &VmConfig) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let vm_config = config.to_vm_config();
        let b_vm_config = Box::new(vm_config);
        let mut stat = self.new_stat(stat_defer::CALLEE_ACT_CREATE_VM.to_string());
        let _ = ch
            .send_request(ApiRequest::VmCreate(b_vm_config))
            .map_err(|e| self.status_err(format!("Create vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Create vm failed:{}", e)))?;
        stat.set_ok();
        Ok(())
    }

    pub async fn boot_vm(&mut self) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let mut stat = self.new_stat(stat_defer::CALLEE_ACT_BOOT_VM.to_string());
        let _ = ch
            .send_request(ApiRequest::VmBoot)
            .map_err(|e| self.status_err(format!("Boot vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Boot vm failed:{}", e)))?;
        self.status = HypStatus::Running;
        stat.set_ok();
        Ok(())
    }

    pub async fn snapshot_vm(&self, path: &str, snapshot_type: SnapshotType) -> CResult<()> {
        self.snapshot_vm_with_memory(path, None, snapshot_type, true)
            .await
    }

    /// `include_memory = false` writes only `snapshot/config.json` and does
    /// not pause the VM: the guest must stay running to thaw its own filesystem.
    pub async fn snapshot_vm_with_memory(
        &self,
        path: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
        include_memory: bool,
    ) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let snap_config = Arc::new(SnapshotConfig {
            destination_url: path.to_string(),
            memory_vol_url,
            snapshot_type,
            include_memory,
            ..Default::default()
        });
        let _ = ch
            .send_request(ApiRequest::VmSnapshot(snap_config, None))
            .map_err(|e| self.status_err(format!("Snapshot vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Snapshot vm failed:{}", e)))?;
        Ok(())
    }

    /// Start a fork-based snapshot and return the receiver that will deliver
    /// the VMM terminal event. The VMM call itself returns as soon as the dump
    /// child is forked; waiting for the event is the caller's job and must not
    /// hold the hypervisor mutex.
    pub async fn snapshot_vm_fork(
        &self,
        path: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
        include_memory: bool,
    ) -> CResult<Receiver<NotifyEvent>> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let snap_config = Arc::new(SnapshotConfig {
            destination_url: path.to_string(),
            memory_vol_url,
            snapshot_type,
            include_memory,
            fork: true,
            ..Default::default()
        });
        let (tx, rx) = channel::<NotifyEvent>();
        let _ = ch
            .send_request(ApiRequest::VmSnapshot(snap_config, Some(tx)))
            .map_err(|e| self.status_err(format!("Snapshot vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Snapshot vm failed:{}", e)))?;
        Ok(rx)
    }

    /// Block for the terminal event of a fork-based snapshot. No lock is held
    /// while waiting so a concurrent SnapshotResume (VmResume) can proceed.
    pub async fn wait_snapshot_complete(rx: Receiver<NotifyEvent>) -> CResult<u64> {
        match tokio::task::spawn_blocking(move || rx.recv())
            .await
            .map_err(|e| format!("snapshot wait task failed: {e}"))?
        {
            Ok(NotifyEvent::SnapshotComplete { written_bytes }) => Ok(written_bytes),
            Ok(NotifyEvent::SnapshotFail) => {
                Err("snapshot vm failed: dump child reported failure".into())
            }
            Ok(NotifyEvent::SnapshotCancelled) => Err("snapshot vm failed: cancelled".into()),
            Ok(ev) => Err(format!("snapshot vm failed: {ev:?}")),
            Err(e) => Err(format!(
                "snapshot vm failed: terminal event channel closed: {e}"
            )),
        }
    }

    pub async fn pause_vm(&self) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let _ = ch
            .send_request(ApiRequest::VmPause)
            .map_err(|e| self.status_err(format!("Pause vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Pause vm failed:{}", e)))?;

        Ok(())
    }

    pub async fn resume_vm(&self) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let _ = ch
            .send_request(ApiRequest::VmResume)
            .map_err(|e| self.status_err(format!("Resume vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Resume vm failed:{}", e)))?;

        Ok(())
    }

    pub async fn restore_vm(&self, config: config::RestoreConfig) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let mut stat = self.new_stat(stat_defer::CALLEE_ACT_RESTORE_VM.to_string());
        let restore_config = Arc::new(config);
        let _ = ch
            .send_request(ApiRequest::VmRestore(restore_config))
            .map_err(|e| self.status_err(format!("Restore vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Restore vm failed:{}", e)))?;
        stat.set_ok();
        Ok(())
    }

    /// Resize VM vCPUs and/or RAM via Cloud Hypervisor.
    ///
    /// Note: Cloud Hypervisor provides 8 ACPI memory hotplug slots
    /// (`HOTPLUG_COUNT = 8` in `hypervisor/vmm/src/memory_manager.rs`), and
    /// hotplugged regions persist across VM snapshots. A 9th chained memory
    /// growth on the same VM-snapshot lineage fails explicitly with
    /// `NoSlotAvailable`.
    pub async fn resize_vm(
        &self,
        desired_vcpus: Option<u8>,
        desired_ram: Option<u64>,
    ) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        let data = Arc::new(VmResizeData {
            desired_vcpus,
            desired_ram,
            desired_balloon: None,
        });
        let _ = ch
            .send_request(ApiRequest::VmResize(data))
            .map_err(|e| self.status_err(format_resize_vm_error(&e)))?
            .map_err(|e| self.status_err(format_resize_vm_error(&e)))?;
        Ok(())
    }

    /// Hot-add a virtiofs device to the running VM and return its guest PCI BDF.
    pub async fn add_fs(&self, config: FsConfig) -> CResult<String> {
        let vmm = self
            .ch
            .as_ref()
            .ok_or_else(|| self.status_err("hypervisor vmm is None".to_string()))?
            .clone();
        let ch = vmm.lock_owned().await;
        let fs_config = Arc::new(config);
        // `VmmInstance::send_request` blocks synchronously on an `mpsc::Receiver`
        // while the VMM thread creates the PCI device. Run it on Tokio's blocking
        // pool so the shim's 2-worker-thread runtime stays responsive for Task RPCs.
        let rsp =
            tokio::task::spawn_blocking(move || ch.send_request(ApiRequest::VmAddFs(fs_config)))
                .await
                .map_err(|e| self.status_err(format!("Add fs join failed:{}", e)))?
                .map_err(|e| self.status_err(format!("Add fs failed:{}", e)))?
                .map_err(|e| self.status_err(format!("Add fs failed:{}", e)))?;
        if let ApiResponsePayload::VmAction(Some(payload)) = rsp {
            let ret = serde_json::from_slice::<PciDeviceInfo>(&payload)
                .map_err(|e| self.status_err(format!("Decode Add fs response failed:{}", e)))?;
            return Ok(ret.bdf.to_string());
        }
        Ok(String::new())
    }

    /// Remove a PCI device previously hot-added with `add_fs`. `id` is the
    /// device id, which for virtiofs is the tag.
    pub async fn remove_device(&self, id: &str) -> CResult<()> {
        let vmm = self
            .ch
            .as_ref()
            .ok_or_else(|| self.status_err("hypervisor vmm is None".to_string()))?
            .clone();
        let ch = vmm.lock_owned().await;
        let data = Arc::new(VmRemoveDeviceData { id: id.to_string() });
        tokio::task::spawn_blocking(move || ch.send_request(ApiRequest::VmRemoveDevice(data)))
            .await
            .map_err(|e| self.status_err(format!("Remove device join failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Remove device failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Remove device failed:{}", e)))?;
        Ok(())
    }

    pub async fn set_fs(&self, config: FsConfig) -> CResult<()> {
        infof!(self.log, "update fs allow dir start");
        let ch = self.ch.as_ref().unwrap().lock().await;
        let fs_config = Arc::new(config);
        let _ = ch
            .send_request(ApiRequest::VmSetFs(fs_config))
            .map_err(|e| self.status_err(format!("Setfs vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Setfs vm failed:{}", e)))?;
        infof!(self.log, "update fs allow dir finish");
        Ok(())
    }

    pub async fn add_dev(&self, config: DeviceConfig) -> CResult<String> {
        let id = config.id.clone().unwrap_or("".to_string());
        let id_pre = if let Some(id_pre) = id.split_once("-") {
            id_pre.0.to_string()
        } else {
            "".to_string()
        };
        let act = format!("{}-{}", CALLE_ACTION_ADD_DEV_PRE, id_pre);
        let mut stat = self.new_stat(act);
        let ch = self.ch.as_ref().unwrap().lock().await;
        let dev_config = Arc::new(config);
        let rsp = ch
            .send_request(ApiRequest::VmAddDevice(dev_config))
            .map_err(|e| self.status_err(format!("Add device failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Add device failed:{}", e)))?;

        match rsp {
            ApiResponsePayload::VmAction(Some(payload)) => {
                let ret = serde_json::from_slice::<PciDeviceInfo>(&payload).unwrap();
                return Ok(ret.bdf.to_string());
            }
            _ => {}
        }
        stat.set_ok();
        Ok("".to_string())
    }

    pub async fn remove_dev(&self, config: VmRemoveDeviceData) -> CResult<()> {
        infof!(self.log, "remove dev:{} start", config.id.clone());
        let ch = self.ch.as_ref().unwrap().lock().await;
        let dev_config = Arc::new(config);
        let _ = ch
            .send_request(ApiRequest::VmRemoveDevice(dev_config))
            .map_err(|e| self.status_err(format!("Rm device failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Rm device failed:{}", e)))?;
        infof!(self.log, "remove dev finish");
        Ok(())
    }

    pub async fn stop_vm(&self) -> CResult<()> {
        Ok(())
    }

    /// Delete the current VM (cube-hypervisor `VmDelete`).
    /// The VMM shuts down the VM if still running, then destroys the VM object.
    /// After this call the hypervisor process is still alive and can host a new VM
    /// (e.g. restored from a snapshot via `resume_vm_cube_with_config`).
    pub async fn delete_vm(&self) -> CResult<()> {
        let Some(ch) = self.ch.as_ref() else {
            return Ok(());
        };
        let ch = ch.lock().await;
        let _ = ch
            .send_request(ApiRequest::VmDelete)
            .map_err(|e| self.status_err(format!("Delete vm failed:{}", e)))?
            .map_err(|e| self.status_err(format!("Delete vm failed:{}", e)))?;
        Ok(())
    }

    pub async fn wait_notify(&self, timeout: Duration) -> CResult<NotifyEvent> {
        if let Some(recv) = &self.ev_receiver {
            let rx = recv.lock().await;
            return tokio::task::block_in_place(move || match rx.recv_timeout(timeout) {
                Ok(ev) => Ok(ev),
                Err(_e) => Err(format!(
                    "Receive event timeout after {}ms",
                    timeout.as_millis()
                )),
            });
        }
        Err("Receiver is uninitialized".to_string())
    }

    pub fn try_wait_notify(&self) -> CResult<NotifyEvent> {
        if let Some(recv) = &self.ev_receiver {
            let rx = {
                if let Ok(rx) = recv.try_lock() {
                    rx
                } else {
                    return Err("Receiver is busying".to_string());
                }
            };
            return match rx.try_recv() {
                Ok(ev) => Ok(ev),
                Err(e) => Err(format!("Receive event failed:{}", e)),
            };
        }
        Err("Receiver is uninitialized".to_string())
    }

    pub async fn join(&mut self) -> CResult<()> {
        let mut ch = self.ch.as_mut().unwrap().lock().await;
        ch.join().map_err(|e| format!("join ch failed:{}", e))
    }

    pub async fn pause_vm_cube(&self, path: &str) -> CResult<()> {
        self.pause_vm_cube_with_config(path, None, SnapshotType::Full)
            .await
    }

    /// Pause the VM and write a snapshot, then delete the VM. When
    /// `memory_vol_url` is set, memory ranges are stored on that CubeCow (or
    /// other) volume while config/state still land under `destination_url` —
    /// the same layout CommitSandbox / cube-runtime snapshot uses.
    /// `snapshot_type` is the same Full / Incremental / SoftDirty choice
    /// CommitSandbox sends via `--snapshot-type`.
    ///
    /// A keep-vm pause must not use this path (it tears the VM down); it
    /// composes the existing `VmPause` and `VmSnapshot` APIs instead.
    pub async fn pause_vm_cube_with_config(
        &self,
        destination_url: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
    ) -> CResult<()> {
        let snap_config = Arc::new(SnapshotConfig {
            destination_url: destination_url.to_string(),
            snapshot_type,
            memory_vol_url,
            ..Default::default()
        });
        let ch = self.ch.as_ref().unwrap().lock().await;
        let _ = ch
            .send_request(ApiRequest::VmPauseToSnapshot(snap_config))
            .map_err(|e| self.status_err(format!("pause vm to snapshot failed:{}", e)))?
            .map_err(|e| self.status_err(format!("pause vm to snapshot failed:{}", e)))?;

        Ok(())
    }

    pub async fn resume_vm_cube(&self, path: &str) -> CResult<()> {
        let restore_config = Arc::new(RestoreConfig {
            source_url: path.into(),
            ..Default::default()
        });
        let ch = self.ch.as_ref().unwrap().lock().await;
        let _ = ch
            .send_request(ApiRequest::VmResumeFromSnapshot(restore_config))
            .map_err(|e| self.status_err(format!("resume vm from snapshot failed:{}", e)))?
            .map_err(|e| self.status_err(format!("resume vm from snapshot failed:{}", e)))?;

        Ok(())
    }

    pub async fn resume_vm_cube_with_config(&self, config: RestoreConfig) -> CResult<()> {
        let restore_config = Arc::new(config);
        let Some(ch) = self.ch.as_ref() else {
            return Err(
                self.status_err("resume vm from snapshot failed: VMM not launched".to_string())
            );
        };
        let ch = ch.lock().await;
        let _ = ch
            .send_request(ApiRequest::VmResumeFromSnapshot(restore_config))
            .map_err(|e| self.status_err(format!("resume vm from snapshot failed:{}", e)))?
            .map_err(|e| self.status_err(format!("resume vm from snapshot failed:{}", e)))?;

        Ok(())
    }
}

fn format_resize_vm_error(err: &impl fmt::Display) -> String {
    let msg = err.to_string();
    if msg.contains("NoSlotAvailable") {
        format!(
            "Resize vm failed: ACPI memory hotplug slot limit (8) exceeded across chained \
             snapshot resizes; rebuild from a fresh template or fs-only snapshot to reset \
             slots ({})",
            msg
        )
    } else {
        format!("Resize vm failed:{}", msg)
    }
}

#[cfg(test)]
mod tests {
    use super::format_resize_vm_error;

    #[test]
    fn format_resize_vm_error_explains_no_slot_available() {
        let err = format_resize_vm_error(&"Memory manager error: NoSlotAvailable");
        assert!(err.contains("ACPI memory hotplug slot limit (8) exceeded"));
        assert!(err.contains("NoSlotAvailable"));
    }

    #[test]
    fn format_resize_vm_error_preserves_other_errors() {
        let err = format_resize_vm_error(&"Memory manager error: InvalidSize");
        assert_eq!(err, "Resize vm failed:Memory manager error: InvalidSize");
    }
}
