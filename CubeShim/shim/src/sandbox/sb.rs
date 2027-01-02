// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use std::collections::{HashMap, HashSet};
use std::fs as stdfs;
use std::net::IpAddr;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Instant;

use chrono::{DateTime, Utc};
use containerd_shim::event::Event;
use containerd_shim::protos::events::task::TaskOOM;
use containerd_shim::protos::protobuf::MessageDyn;
use containerd_shim::{Error, Result};
use cube_hypervisor::config::{BackendFsConfig, RestoreConfig};
use cube_hypervisor::vm_config::{DeviceConfig, DiskConfig, FsConfig, IvshmemConfig};
use cube_hypervisor::{SnapshotType, VmRemoveDeviceData};
use oci_spec::runtime::{LinuxResources, Process, Spec};
use protoc::{agent, agent_ttrpc, health, health_ttrpc};
use tokio::sync::mpsc::{channel, Sender};
use tokio::sync::{watch, Mutex, OwnedMutexGuard};
use tokio::time::{sleep, Duration};
use ttrpc::context::{self, Context};
use ttrpc::r#async::Client;

use super::config::{Fs, ANNO_VMM_FS, VIRTIO_FS_ID, VIRTIO_FS_TAG};
use super::device;
use super::disk::Disk;
use super::pmem::Pmem;
use super::snapshot_mode::{
    SnapshotMode, ERR_FREEZE_FAILED, ERR_FREEZE_UNSUPPORTED, ERR_ROOTFS_UNSUPPORTED,
    ERR_THAW_FAILED,
};
use crate::capabilities;
use crate::common::utils::{self, AsyncUtils, Utils};
use crate::common::{CResult, GUEST_VIRTIOFS_MNT_PATH_DEPRECATED};
use crate::container::container_mgr::{ContainerInfo, EXIT_CODE_255};
use crate::container::{exec::Tty, Container, GUEST_DEV_SHM};
use crate::guest_trace::TracePuller;
use crate::hypervisor::config::{HypConfig, VmConfig};
use crate::hypervisor::cube_hypervisor as CH;
use crate::hypervisor::snapshot::SnapshotInfo;
use crate::log::{stat_defer, Log};
use crate::sandbox::config;
use crate::telemetry::{self, Trace};
use crate::{debugf, errf, infof, warnf};

#[path = "snapshot_fork.rs"]
mod snapshot_fork;
pub(crate) use snapshot_fork::{
    fork_snapshot_resume_action_state, release_unstarted_fork_snapshot, renew_fork_snapshot,
    ForkSnapshotResumeAction, ForkSnapshotState,
};

//use tokio_uring::fs::UnixStream;

const ANNO_SANDBOX_DNS: &str = "cube.sandbox.dns";
const ANNO_ENABLE_IVSHMEM: &str = "cube.master.enable_ivshmem";
const ANNO_CGROUP_MODE: &str = "cube.master.cgroup_mode";
const IVSHMEM_DEFAULT_SIZE: usize = 1 * 1024 * 1024; // 1MB

/// Bounded reconnects for the restore-thaw window: a freshly restored guest
/// transiently refuses or resets the first connections until its runtime
/// settles. Both steps are safe to repeat (fresh channel; idempotent RPCs).
const RECONNECT_ATTEMPTS: u32 = 5;
const RECONNECT_BACKOFF_MS: u64 = 200;
/// Fallback for requests without a ttrpc deadline.
const RECONNECT_DEADLINE: Duration = Duration::from_secs(10);

// ttrpc already bounds the entire handler when the caller supplied a deadline.
async fn wait_for_reconnect<T>(
    has_deadline: bool,
    retry: impl std::future::Future<Output = T>,
) -> std::result::Result<T, tokio::time::error::Elapsed> {
    if has_deadline {
        Ok(retry.await)
    } else {
        tokio::time::timeout(RECONNECT_DEADLINE, retry).await
    }
}

/// How often the snapshot recovery task re-checks the lease and retries a
/// release that failed.
const SNAPSHOT_RECOVERY_INTERVAL: Duration = Duration::from_secs(10);
/// Upper bound on release attempts after the lease expired without a renewal;
/// the sandbox is destroyed beyond it.
const SNAPSHOT_RECOVERY_ATTEMPTS: u32 = 6;
/// Bounded lease for a paused VM kept alive by PauseToSnapshot(keep_vm=true).
/// Cubelet finishes its pause publish (120 s work budget) or destroys/resumes
/// the VM well inside this window; an abandoned lease auto-resumes the guest.
const PAUSE_KEEP_VM_LEASE_SECS: u64 = 300;
/// Deadline for the guest freeze RPC; must exceed the agent's own 30 s timeout.
const FREEZE_RPC_TIMEOUT: Duration = Duration::from_secs(35);

/// RPC context for guest freeze/thaw calls; the ttrpc client applies the
/// context timeout to the response wait, so this bounds the call.
fn freeze_rpc_context() -> Context {
    context::with_timeout(FREEZE_RPC_TIMEOUT.as_nanos() as i64)
}

/// Outer `tokio::time::timeout` backstop for the same calls; must sit strictly
/// above [`FREEZE_RPC_TIMEOUT`], which is the timer that normally ends the call.
const FREEZE_CALL_BACKSTOP: Duration = Duration::from_secs(FREEZE_RPC_TIMEOUT.as_secs() + 2);

#[derive(serde::Deserialize)]
struct SnapshotDisks {
    #[serde(default)]
    disks: Vec<SnapshotDiskId>,
}

#[derive(serde::Deserialize)]
struct SnapshotDiskId {
    id: Option<String>,
}

#[derive(Debug, PartialEq, Eq)]
enum SandBoxState {
    Normal,
    Paused,
    RollingBack,
    Exited,
}

/// What the capture window is holding still. `Rootfs` keeps the VM running;
/// only the guest filesystem is frozen.
#[derive(Clone, Debug, PartialEq, Eq)]
enum SnapshotHold {
    VmPaused,
    Rootfs { mount_point: String },
}

enum SnapshotFreezeState {
    Idle,
    Frozen {
        id: String,
        deadline: Instant,
        hold: SnapshotHold,
    },
    Expired {
        id: String,
    },
}

impl SnapshotFreezeState {
    /// Records a failed hold. The state is only cleared once a thaw proves
    /// the guest is writable again; until then the recovery task owns the disk.
    fn failed_hold(&mut self, released: bool) {
        if released {
            *self = Self::Idle;
            return;
        }
        if let Self::Frozen { deadline, .. } = self {
            // No renewal is coming: let the recovery task start releasing now.
            *deadline = Instant::now();
        }
    }

    fn resume_needed(&self, snapshot_id: &str) -> CResult<bool> {
        match self {
            Self::Idle => Ok(false),
            Self::Frozen { id, .. } if id == snapshot_id => Ok(true),
            Self::Expired { id } if id == snapshot_id => {
                Err("snapshot freeze lease expired; the shim released the sandbox itself".into())
            }
            _ => Err("snapshot id does not match frozen VM".into()),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct PendingRootfsResize {
    guest_mount_point: String,
    host_path: String,
    expected_device_size_bytes: u64,
}

#[derive(Clone)]
pub struct SandBox {
    id: String,
    conn: Option<Arc<Mutex<Client>>>,
    pub(super) client: Option<Arc<Mutex<agent_ttrpc::AgentServiceClient>>>,
    spec: Spec,
    conf: config::Config,
    pub(super) ctx: Context,
    ch: Option<Arc<Mutex<CH::CubeHypervisor>>>,
    containers: Arc<Mutex<HashMap<String, Container>>>,
    pub(super) log: Log,
    inited: bool,
    pid: u32,
    tx_containerd: Sender<(String, Box<dyn MessageDyn>)>,
    debug: bool,
    state: Arc<Mutex<SandBoxState>>,
    exit_info: Arc<Mutex<Option<(u32, DateTime<Utc>)>>>,
    snapshot_frozen: Arc<Mutex<SnapshotFreezeState>>,
    fork_snapshot: Arc<Mutex<snapshot_fork::ForkSnapshotState>>,
    /// Bumped on every fork-snapshot state transition so an early
    /// SnapshotResume can wait without holding any shim lock.
    fork_snapshot_tick: watch::Sender<u64>,
    /// Deadline of the live VM kept paused by PauseToSnapshot(keep_vm=true);
    /// None when no keep-vm pause is active.
    pause_keep_vm: Arc<Mutex<Option<Instant>>>,
    tx_monitor_exited: Option<Sender<()>>,
    monitor_handle: Option<Arc<tokio::task::JoinHandle<()>>>,
    /// Keeps the monitor's connection alive across stop_watchers' abort (the
    /// task's clone would close it); the checks are disabled, so the point
    /// is the port it keeps reserved.
    monitor_conn: Option<Client>,
    tx_oom_exited: Option<Sender<()>>,
    oom_handle: Option<Arc<tokio::task::JoinHandle<()>>>,
    trace_puller: Arc<Mutex<Option<TracePuller>>>,
    pending_rootfs_resizes: Vec<PendingRootfsResize>,
}

/// Absolute container path that stays below `/`. `.` and repeated slashes
/// are ignored. Any `..` is rejected instead of being resolved.
fn valid_container_mount_path(path: &str) -> bool {
    if !path.starts_with('/') || path.contains('\0') {
        return false;
    }
    let mut saw = false;
    for part in path.split('/') {
        if part.is_empty() || part == "." {
            continue;
        }
        if part == ".." {
            return false;
        }
        saw = true;
    }
    saw
}

/// Once teardown starts, both locks must stay held until rollback succeeds
/// or the restored VM has been torn down, even if ttrpc drops the handler.
#[derive(Default)]
struct RollbackGuard {
    locks: Option<(OwnedMutexGuard<SandBox>, OwnedMutexGuard<()>)>,
}

impl RollbackGuard {
    fn start_cleanup(&mut self) -> Option<tokio::task::JoinHandle<()>> {
        let (mut sb, lifecycle) = self.locks.take()?;
        Some(tokio::spawn(async move {
            sb.teardown_vm_and_mark_exited(EXIT_CODE_255).await;
            drop(lifecycle);
        }))
    }
}

impl Drop for RollbackGuard {
    fn drop(&mut self) {
        // Dropping a JoinHandle detaches the cleanup task.
        drop(self.start_cleanup());
    }
}

impl SandBox {
    pub fn new(
        id: String,
        log: Log,
        debug: bool,
        tx_containerd: Sender<(String, Box<dyn MessageDyn>)>,
    ) -> Self {
        let mut hyp_config = HypConfig {
            debug,
            log_level: log::LevelFilter::Info,
            sandbox_id: id.clone(),
            ch_http_api: Some(Utils::chapi_path(id.as_str())),
        };

        if debug {
            hyp_config.log_level = log::LevelFilter::Debug;
        }
        let ch: CH::CubeHypervisor = CH::CubeHypervisor::new(hyp_config, log.clone());
        let (fork_snapshot_tick, _) = watch::channel(0u64);

        SandBox {
            id,
            conn: None,
            client: None,
            spec: Spec::default(),
            conf: config::Config::default(),
            ctx: context::with_timeout(1000 * 1000 * 1000 * 3),
            ch: Some(Arc::new(Mutex::new(ch))),
            containers: Arc::new(Mutex::new(HashMap::new())),
            log,
            inited: false,
            pid: std::process::id(),
            tx_containerd,
            debug,
            state: Arc::new(Mutex::new(SandBoxState::Normal)),
            exit_info: Arc::new(Mutex::new(None)),
            snapshot_frozen: Arc::new(Mutex::new(SnapshotFreezeState::Idle)),
            fork_snapshot: Arc::new(Mutex::new(snapshot_fork::ForkSnapshotState::Idle)),
            fork_snapshot_tick,
            pause_keep_vm: Arc::new(Mutex::new(None)),
            tx_monitor_exited: None,
            monitor_handle: None,
            monitor_conn: None,
            tx_oom_exited: None,
            oom_handle: None,
            trace_puller: Arc::new(Mutex::new(None)),
            pending_rootfs_resizes: Vec::new(),
        }
    }

    pub fn app_snapshot_create(&self) -> bool {
        self.conf.app_snapshot_create
    }

    pub fn app_snapshot_restore(&self) -> bool {
        self.conf.app_snapshot_restore
    }

    /// True when Cubelet recreates the same sandbox from a pause snapshot.
    /// Guest mounts (virtiofs + binds) are already in restored memory.
    pub fn pause_resume(&self) -> bool {
        self.annotation_present(config::ANNO_PAUSE_SNAPSHOT_ID)
    }

    /// True when Cubelet creates a new sandbox from a runtime snapshot.
    /// Guest mounts are already in restored memory, same as pause_resume.
    pub fn from_snapshot(&self) -> bool {
        self.annotation_present(config::ANNO_RUNTIME_SNAPSHOT_ID)
    }

    /// Pause resume or FromSnap: reconnect host virtiofs, do not remount guest.
    pub fn guest_mount_restore(&self) -> bool {
        self.pause_resume() || self.from_snapshot()
    }

    fn annotation_present(&self, key: &str) -> bool {
        self.spec
            .annotations()
            .as_ref()
            .and_then(|anno| anno.get(key))
            .map(|v| !v.trim().is_empty())
            .unwrap_or(false)
    }

    pub fn normal_create(&self) -> bool {
        !(self.conf.app_snapshot_create || self.conf.app_snapshot_restore)
    }

    pub fn inited(&self) -> bool {
        self.inited
    }

    pub fn init(&mut self, spec: Spec) -> CResult<()> {
        self.spec = spec;
        let annotations = self.spec.annotations();
        self.conf = config::Config::new(annotations)?;
        if self.conf.app_snapshot_restore {
            let snapshot_base = annotations
                .as_ref()
                .and_then(|anno| anno.get(config::ANNO_SNAPSHOT_BASE))
                .map(|value| value.trim())
                .unwrap_or("");
            let snapshot_memory_vol_url = annotations
                .as_ref()
                .and_then(|anno| anno.get(config::ANNO_SNAPSHOT_MEMORY_VOL_URL))
                .map(|value| value.trim())
                .unwrap_or("");
            if snapshot_memory_vol_url.is_empty() {
                let mut annotation_keys = annotations
                    .as_ref()
                    .map(|anno| anno.keys().cloned().collect::<Vec<_>>())
                    .unwrap_or_default();
                annotation_keys.sort();
                return Err(format!(
                    "app snapshot restore requires fresh memory_vol_url annotation (cube.vm.snapshot.memory_vol_url); upstream must resolve the template memory volume for this start, snapshot_base:{}, annotation_keys:{:?}",
                    snapshot_base, annotation_keys
                ));
            } else {
                infof!(
                    self.log,
                    "snapshot restore init using snapshot_base:{}, memory_vol_url:{}",
                    snapshot_base,
                    snapshot_memory_vol_url
                );
            }
        }
        let mut vm_dir = PathBuf::from(utils::VM_PATH);
        vm_dir.push(self.id.clone());
        stdfs::create_dir_all(vm_dir).map_err(|e| format!("Mkdir vm run dir failed:{}", e))?;
        self.inited = true;
        Ok(())
    }

    pub fn deinit(&mut self, _spec: Spec) {
        if let Err(e) = Utils::clean_sandbox_resource(&self.id) {
            warnf!(self.log, "clean resource failed:{}", e)
        }
    }

    fn new_create_stat(&self, callee_act: String) -> stat_defer::StatDefer {
        stat_defer::StatDefer::new(
            self.id.clone(),
            stat_defer::CALLEE_AGENT.to_string(),
            stat_defer::ACT_CREATE.to_string(),
            callee_act,
            self.log.clone(),
        )
    }

    /// Connect + reset with bounded retries. Restores are retried because
    /// the guest is thawed from a snapshot with its connections just RST and
    /// transiently refuses or resets the first connections while its runtime
    /// settles -- every restored guest, including an ordinary create from a
    /// template snapshot. A VM booted from scratch (snapshot == false) gets
    /// a single attempt: a booted guest has no carried connection state, so
    /// a failure there is permanent. Every error class is retried: the
    /// transient surfaces both at the connect handshake and at the first
    /// RPC. What follows the first RPC is not retried: it is not idempotent,
    /// and reset_guest passing is the signal that the guest can serve again.
    async fn connect_agent_with_retry(&mut self, restore: bool, has_deadline: bool) -> CResult<()> {
        // One stat for the whole sequence: a failed attempt that a later one
        // supersedes must not record an Err.
        let mut stat =
            restore.then(|| self.new_create_stat(stat_defer::CALLEE_ACT_RESET_VM.to_string()));
        let mut last_err = None;
        let retry = async {
            let max_attempts = if restore { RECONNECT_ATTEMPTS } else { 1 };
            let mut attempt = 0;
            loop {
                attempt += 1;
                let res: CResult<()> = async {
                    self.connect_agent().await?;
                    if restore {
                        self.reset_guest().await?;
                    }
                    Ok(())
                }
                .await;
                match res {
                    Ok(()) => return Ok(()),
                    Err(e) if attempt < max_attempts => {
                        warnf!(
                            self.log,
                            "reconnect attempt {}/{} failed: {}, retrying",
                            attempt,
                            max_attempts,
                            e
                        );
                        last_err = Some(e);
                        tokio::time::sleep(Duration::from_millis(RECONNECT_BACKOFF_MS)).await;
                    }
                    Err(e) => return Err(e),
                }
            }
        };
        wait_for_reconnect(has_deadline, retry)
            .await
            .map_err(|_| {
                format!(
                    "agent reconnect exceeded the deadline (last attempt: {})",
                    last_err.as_deref().unwrap_or("still in flight")
                )
            })??;
        if let Some(stat) = stat.as_mut() {
            stat.set_ok();
        }
        Ok(())
    }

    async fn connect_agent(&mut self) -> CResult<()> {
        let conn = AsyncUtils::connect_agent_inner(&self.id).await?;
        let client = Arc::new(Mutex::new(agent_ttrpc::AgentServiceClient::new(
            conn.clone(),
        )));
        *self.trace_puller.lock().await = TracePuller::spawn(client.clone(), self.id.clone());
        self.conn = Some(Arc::new(Mutex::new(conn)));
        self.client = Some(client);

        Ok(())
    }

    pub(crate) async fn pause_vm_forbidding(&self) -> bool {
        let containers = self.containers.lock().await;
        for (_, c) in containers.iter() {
            if c.pause_vm_forbidding().await {
                return true;
            }
        }
        false
    }
    async fn disconnect_agent(&mut self) -> CResult<()> {
        self.stop_watchers().await;

        let mut containers = self.containers.lock().await;
        for (_, c) in containers.iter_mut() {
            c.unset_client().await;
        }
        self.client = None;
        self.conn = None;
        self.monitor_conn = None;
        Ok(())
    }

    /// Pause-time teardown that leaves the agent channel and the fwd log conns
    /// alive across the freeze (the guest learns of them via the restore-side
    /// RST). A connection should not be closed here: a close that races the
    /// freeze leaves a stale socket in the guest that collides with the first
    /// reconnection after resume. The monitor's health connection is carried
    /// too (monitor_conn holds it open through the abort); carried ports
    /// stay reserved in the restored muxer. disconnect_agent remains for
    /// rollback.
    async fn quiesce_agent_for_pause(&mut self) {
        self.stop_watchers().await;
        let mut containers = self.containers.lock().await;
        for (_, c) in containers.iter_mut() {
            c.quiesce_for_pause().await;
        }
    }

    /// Stop the monitor / oom watcher tasks; shared by quiesce (pause) and
    /// disconnect (rollback): whatever holds a clone of the agent client must
    /// be stopped before the connection is dealt with.
    async fn stop_watchers(&mut self) {
        self.trace_puller.lock().await.take();
        //stop monitor
        if let Some(tx) = self.tx_monitor_exited.as_ref() {
            let _ = tx.try_send(());
        }
        if let Some(handle) = self.monitor_handle.take() {
            handle.abort();
        }
        //stop watch oom event
        if let Some(tx) = self.tx_oom_exited.as_ref() {
            let _ = tx.try_send(());
        }
        if let Some(handle) = self.oom_handle.take() {
            handle.abort();
        }
    }

    /// Signal every container's init log forwarders to stop without waiting:
    /// pause keeps them across the freeze, and once the VM is torn down their
    /// reads fail -- without this they retry until the shim is reaped. Slot
    /// reuse drains via start_log_forward.
    async fn stop_log_forward_detached(&self) {
        let mut containers = self.containers.lock().await;
        for (_, c) in containers.iter_mut() {
            c.stop_log_forward_detached().await;
        }
    }

    fn get_storages(&mut self) -> CResult<Vec<agent::Storage>> {
        let mut storages = Vec::new();

        if self.normal_create() {
            //default config
            if self.conf.fs.is_some() {
                let virtiofs = agent::Storage {
                    driver: "virtio-fs".to_string(),
                    source: "cubeShared".to_string(),
                    fstype: "virtiofs".to_string(),
                    options: vec!["ro".to_string()].into(),
                    mount_point: GUEST_VIRTIOFS_MNT_PATH_DEPRECATED.to_string(),
                    ..Default::default()
                };
                storages.push(virtiofs);
            }
        }
        // Pause / FromSnap: keep virtiofs devices (restore_virtiofs_configs)
        // but do not ask the agent to remount — guest mountpoints are already live.
        // Every other start, including template build and restart, mounts here.
        let skip_virtiofs_guest_mount = self.app_snapshot_restore() && self.guest_mount_restore();
        if !skip_virtiofs_guest_mount {
            for fs in self.conf.virtiofs.iter() {
                debugf!(self.log, "add virtiofs: {:?}", fs.id.clone());
                let mut virtiofs = agent::Storage {
                    driver: "virtio-fs".to_string(),
                    source: fs.id.clone(),
                    fstype: "virtiofs".to_string(),
                    options: vec![].into(),
                    ..Default::default()
                };
                virtiofs.mount_point = Utils::virtiofs_guest_base(fs.id.clone());
                storages.push(virtiofs);
            }
        } else if skip_virtiofs_guest_mount {
            infof!(
                self.log,
                "memory restore: skip virtio-fs storages for agent (guest mounts kept)"
            );
        }

        let shm = agent::Storage {
            driver: "ephemeral".to_string(),
            source: "shm".to_string(),
            fstype: "tmpfs".to_string(),
            options: vec![
                "noexec".to_string(),
                "nosuid".to_string(),
                "nodev".to_string(),
                "mode=1777".to_string(),
                "size=67108864".to_string(),
            ]
            .into(),
            mount_point: GUEST_DEV_SHM.to_string(),
            ..Default::default()
        };
        storages.push(shm);

        //pmem
        for (i, p) in self.conf.pmem.iter().enumerate() {
            if p.placeholder {
                continue;
            }
            //let dev_path = p.guest_device_path(i);
            //let g_mount_point = p.guest_mount_point(i);
            let ps = agent::Storage {
                driver: Pmem::driver(),
                source: Pmem::guest_device_path(i as u32),
                fstype: p.fs_type.clone(),
                mount_point: Pmem::guest_mount_point(i as u32),
                options: vec!["ro".to_string(), "dax".to_string()].into(),
                ..Default::default()
            };

            infof!(self.log, "found pmem:{p:?}");
            storages.push(ps.clone());
        }

        //disk
        for (i, d) in self.conf.disk.iter().enumerate() {
            let ds = agent::Storage {
                driver: Disk::driver(),
                source: Disk::guest_device_path(i as u32),
                fstype: d.fs_type.clone(),
                mount_point: Disk::guest_mount_point(i as u32),
                options: d.opt().into(),
                driver_options: d.driver_opt().into(),
                ..Default::default()
            };
            storages.push(ds);
        }

        //vfio disk
        for d in self.conf.vfio_disks.iter() {
            if d.platform {
                let ds = agent::Storage {
                    driver: Disk::driver(),
                    source: d.guest_pci.clone(),
                    fstype: d.fs_type.clone(),
                    mount_point: d.get_mount_point(),
                    need_format: d.need_format,
                    need_resize: d.need_resize,
                    driver_options: d.driver_opt().into(),
                    ..Default::default()
                };
                storages.push(ds);
            }
        }
        Ok(storages)
    }

    fn get_dns(&self) -> CResult<Vec<String>> {
        let anno = match self.spec.annotations().as_ref() {
            Some(anno) => anno,
            None => return Ok(Vec::new()),
        };

        let dns = match anno.get(ANNO_SANDBOX_DNS) {
            Some(dns) => Utils::anno_to_obj::<Vec<String>>(dns)?,
            None => Vec::new(),
        };

        dns.into_iter()
            .map(|entry| normalize_dns_for_agent(&entry))
            .collect()
    }
    async fn reset_guest(&mut self) -> CResult<()> {
        if self.client.is_none() {
            errf!(self.log, "client is None in reset_guest");
            return Err(format!("client is None"));
        }
        let client = self.client.as_ref().unwrap().lock().await;
        let tm = Utc::now();

        let req = agent::SetGuestDateTimeRequest {
            Sec: tm.timestamp(),
            Usec: tm.timestamp_subsec_micros() as i64,
            ..Default::default()
        };

        client
            .set_guest_date_time(self.ctx.clone(), &req)
            .await
            .map_err(|e| format!("reset guest time failed:{}", e))?;

        let rng = Utils::get_rng()?;
        let req = agent::ReseedRandomDevRequest {
            data: rng,
            ..Default::default()
        };

        client
            .reseed_random_dev(self.ctx.clone(), &req)
            .await
            .map_err(|e| format!("reset reseed random dev failed:{}", e))?;
        Ok(())
    }

    pub async fn create_sandbox(&mut self, trace: &Trace, has_deadline: bool) -> CResult<()> {
        self.conf.vm_res.validate_host_arch()?;
        let snapshot = self.start_vm(trace).await?;

        //todo: app snapshot
        if self.conf.notify_snapshot_ret {
            if let Err(e) = AsyncUtils::notify_snapshot_ret(&self.id, snapshot).await {
                warnf!(self.log, "notify restore ret to oss failed:{}", e);
            }
        }

        trace
            .start(telemetry::SPAN_AGENT_CONNECT)
            .run(self.connect_agent_with_retry(snapshot, has_deadline))
            .await?;

        infof!(self.log, "agent is ready");

        let stage = trace.start(telemetry::SPAN_GUEST_INIT);
        let mut ctx = self.ctx.clone();
        stage.inject(&mut ctx.metadata);
        let mut stat = stage
            .run(async {
                //add vfio device
                if !self.app_snapshot_restore() {
                    self.add_device().await?;
                }

                let storages = self.get_storages()?;
                let dns = self.get_dns()?;
                let stat = self.new_create_stat(stat_defer::CALLEE_ACT_CREATE_SANDBOX.to_string());
                let mut req = agent::CreateSandboxRequest {
                    // 12-char sandbox-ID prefix so the prompt matches cubecli ls.
                    hostname: hostname_from_sandbox_id(&self.id),
                    dns: dns.into(),
                    storages: storages.into(),
                    sandbox_pidns: false,
                    sandbox_id: self.id.clone(),
                    interfaces: self.conf.net.get_pb_interfaces().into(),
                    routes: self.conf.net.get_pb_routes().into(),
                    ARPNeighbors: self.conf.net.get_pb_arps().into(),
                    cube_vip: self.conf.vips.clone(),
                    ..Default::default()
                };

                if snapshot {
                    req.cube_preserve_mem_m = self.conf.vm_res.preserve_memory as u32;
                }

                ctx.timeout_nano = 25 * 1000 * 1000 * 1000;
                if self.app_snapshot_create() {
                    req.start_mode = protoc::agent::StartMode::SNAPSHOT;
                }

                if self.app_snapshot_restore() {
                    req.start_mode = protoc::agent::StartMode::RESTORE;
                }

                {
                    if self.client.is_none() {
                        errf!(self.log, "client is None in create_sandbox");
                        return Err(format!("client is None"));
                    }
                    let client = self.client.as_ref().unwrap().lock().await;

                    client
                        .create_sandbox(ctx, &req)
                        .await
                        .map_err(|e| format!("create sandbox failed:{}", e))?;
                }

                Ok::<_, String>(stat)
            })
            .await?;

        if snapshot && self.conf.vm_res.needs_resize() {
            self.apply_post_restore_resize().await?;
        }

        if !self.pending_rootfs_resizes.is_empty() {
            self.apply_post_restore_rootfs_resize().await?;
        }

        if !self.conf.app_snapshot_create {
            //watch oom
            let (sender, handle) = self.watch_oom().await?;
            self.tx_oom_exited = Some(sender);
            self.oom_handle = Some(Arc::new(handle));

            //monitor guest
            let (sender, handle) = self.monitor_vm(false).await?;
            self.tx_monitor_exited = Some(sender);
            self.monitor_handle = Some(Arc::new(handle));
        }
        stat.set_ok();
        Ok(())
    }

    //this function must be called after CreateSandbox
    async fn monitor_vm(
        &mut self,
        check_agent: bool,
    ) -> CResult<(Sender<()>, tokio::task::JoinHandle<()>)> {
        let mut arc_ch: Option<Arc<Mutex<CH::CubeHypervisor>>> = self.ch.clone();
        if arc_ch.is_none() {
            panic!("BUG: ch is None");
        }
        let (tx, mut rx) = channel::<()>(1);
        let arc_conainers = self.containers.clone();
        let arc_state = self.state.clone();
        let conn = AsyncUtils::connect_agent(&self.id).await?;
        self.monitor_conn = Some(conn.clone());
        let client = health_ttrpc::HealthClient::new(conn);
        let log = self.log.clone();
        let handle = tokio::spawn(async move {
            let ctx = context::with_timeout(1000 * 1000 * 1000 * 5);
            let mut aborted = false;
            let interval = 60;
            let mut counter = 0;
            loop {
                {
                    counter += 1;
                    let ch = arc_ch.as_mut().unwrap().lock().await;
                    let req = health::CheckRequest {
                        ..Default::default()
                    };

                    if let Ok(ev) = ch.try_wait_notify() {
                        if ev != CH::NotifyEvent::VmShutdown {
                            warnf!(log, "recv event:{:?}", ev);
                        } else {
                            aborted = true;
                        }
                    }

                    //no event from ch and it's time to ping agent.
                    if check_agent && counter > interval && !aborted {
                        counter = 0;

                        if let Err(e) = client.check(ctx.clone(), &req).await {
                            infof!(log, "check agent failed:{}", e);
                            aborted = true;
                        }
                    }

                    if aborted {
                        {
                            let mut state = arc_state.lock().await;
                            *state = SandBoxState::Exited;
                        }

                        let containers = arc_conainers.lock().await;
                        for (_, container) in containers.iter() {
                            container.notify_vm_shutdown().await;
                        }
                        break;
                    }
                }
                if let Ok(_) = rx.try_recv() {
                    return;
                }
                sleep(Duration::from_millis(1000)).await;
            }
        });

        Ok((tx, handle))
    }

    pub async fn watch_oom(&self) -> CResult<(Sender<()>, tokio::task::JoinHandle<()>)> {
        if self.client.is_none() {
            errf!(self.log, "client is None in watch_oom");
            return Err(format!("client is None"));
        }
        let client = self.client.as_ref().unwrap().lock().await.clone();
        let tx_containerd = self.tx_containerd.clone();
        let log = self.log.clone();
        let containers = self.containers.clone();
        let (tx, mut rx) = channel::<()>(1);
        let handle = tokio::spawn(async move {
            let req = agent::GetOOMEventRequest::default();
            loop {
                tokio::select! {
                    _ = rx.recv() => {
                        return;
                    }
                    res = client.get_oom_event(context::Context::default(), &req) => {
                        match res {
                            Ok(rsp) => {
                        let real_id = {
                            let mut id = rsp.container_id.clone();
                            let cs = containers.lock().await;
                            for (real_id, c) in cs.iter() {
                                if c.get_id() == rsp.container_id {
                                    id = real_id.clone();
                                    break;
                                }
                            }
                            id
                        };

                                let event = TaskOOM {
                                    container_id: real_id,
                                    ..Default::default()
                                };
                                let topic = event.topic();
                                let _ = tx_containerd.try_send((topic, Box::new(event)));
                            }
                            Err(e) => {
                                errf!(log, "watch oom failed:{}", e);
                                break;
                            }
                        }
                    }
                }
            }
        });
        Ok((tx, handle))
    }

    pub async fn is_empty(&self) -> bool {
        let containers = self.containers.lock().await;
        containers.is_empty()
    }

    pub async fn destroy_sandbox(&mut self) -> CResult<()> {
        let puller = self.trace_puller.lock().await.take();
        if let Some(puller) = puller {
            puller.flush_and_stop().await;
        }
        self.destroy_guest_and_vm().await
    }

    async fn destroy_guest_and_vm(&mut self) -> CResult<()> {
        infof!(self.log, "destroy sandbox start");
        let req = agent::DestroySandboxRequest {
            ..Default::default()
        };

        if self.ch.is_none() {
            infof!(self.log, "ch instance is None");
            return Ok(());
        }
        let mut ch = self.ch.as_mut().unwrap().lock().await;
        //In the context of this 'ch' lock, check whether the VmShutdown event has been received
        let exited = *self.state.lock().await == SandBoxState::Exited;
        if exited {
            infof!(self.log, "vm has exited");
            if let Err(e) = ch.delete_vm().await {
                warnf!(
                    self.log,
                    "best-effort delete_vm on exited sandbox failed: {}",
                    e
                );
            }
            return Ok(());
        }
        if self.client.is_none() {
            infof!(self.log, "client is None");
            return Ok(());
        }
        let client = self.client.as_ref().unwrap().lock().await;

        if let Err(e) = client
            .destroy_sandbox(context::with_timeout(1000 * 1000 * 200), &req)
            .await
        {
            //perhaps the VM has already shutdown.(eg:panic/cube-agent exited/...)
            warnf!(self.log, "destroy sandbox failed:{}, but nothing to do", e)
        }

        infof!(self.log, "wait vm shutdown");

        //wait for the vm shutdown gracefully
        loop {
            match ch.wait_notify(Duration::from_millis(1000)).await {
                Ok(ev) => {
                    if CH::NotifyEvent::VmShutdown != ev {
                        warnf!(
                            self.log,
                            "Not an expected event, expected:{:?}, actual:{:?}",
                            CH::NotifyEvent::VmShutdown,
                            ev
                        );
                        continue;
                    }
                    break;
                }

                //we are in the process of destruction, so the results here are not important.
                Err(e) => {
                    warnf!(
                        self.log,
                        "wait vm shutdown event failed:{}, but nothing to do",
                        e
                    );
                    break;
                }
            }
        }
        infof!(self.log, "wait ch exit");
        if let Err(e) = ch.join().await {
            warnf!(self.log, "join ch failed:{}, but nothing to do", e);
        }
        infof!(self.log, "destroy sandbox finish");
        Ok(())
    }

    pub async fn prepare_resource(&mut self) -> CResult<VmConfig> {
        let mut vc = VmConfig::new(&self.conf.os_image_path, &self.conf.agent_path);
        vc.set_kernel(self.conf.kernel.clone())
            .set_vcpus(self.conf.vm_res.cpu)
            .set_max_vcpus(self.conf.vm_res.effective_max_cpu())
            .set_memory(self.conf.vm_res.memory, false)
            .set_max_memory(self.conf.vm_res.effective_max_memory())
            .add_nets(&self.conf.net)?
            .add_disks(&self.conf.disk)
            .add_virtiofs(&self.conf.virtiofs)
            .add_vsock(self.id.clone());

        // Enable ivshmem device when the template build path sets the internal annotation.
        if self.is_ivshmem_enabled() {
            Self::enable_default_ivshmem(&mut vc, &self.id)
                .map_err(|e| format!("failed to enable ivshmem: {}", e))?;
        }

        if let Some(fs) = self.conf.fs.as_ref() {
            vc.add_fs(fs);
        }
        if self.conf.app_snapshot_create {
            vc.set_memory(self.conf.vm_res.memory, true);
        }

        if self.debug {
            vc.add_cmdline("agent.log=debug".to_string());
        } else {
            vc.add_cmdline("quiet".to_string());
        }
        vc.add_cmdline("highres=off".to_string());
        vc.add_cmdline("clocksource=kvm-clock".to_string());
        if !self.is_legacy_cgroup_mode() {
            vc.add_cmdline("agent.unified_cgroup_hierarchy=true".to_string());
        }

        // Add externally passed pmem
        vc.add_pmems(&self.conf.pmem);

        // Fill derived guest cmdline params before conflict checking.
        if !self.conf.extra_kernel_params.is_empty() {
            let extra_kernel_params = super::kernel_cmdline::fill_damon_monitor_region(
                &self.conf.extra_kernel_params,
                self.conf.vm_res.memory << 20, // MiB -> bytes
            )
            .map_err(|e| format!("invalid kernel cmdline append: {e}"))?;

            let conflicts = vc.check_cmdline_conflicts(&extra_kernel_params);
            if !conflicts.is_empty() {
                return Err(format!(
                    "kernel parameter conflicts detected, cannot create container: {}",
                    conflicts.join("; ")
                ));
            }
            for param in extra_kernel_params {
                vc.add_cmdline(param);
            }
        }

        Ok(vc)
    }

    pub async fn recycle_resource(&mut self) -> CResult<()> {
        Ok(())
    }

    fn is_ivshmem_enabled(&self) -> bool {
        self.spec
            .annotations()
            .as_ref()
            .and_then(|anno| anno.get(ANNO_ENABLE_IVSHMEM))
            .map(|v| v == "true" || v == "1")
            .unwrap_or(false)
    }

    /// Skip the unified cgroup v2 hierarchy injection for guests that must
    /// mount cgroup v1 controllers themselves (e.g. Android init task_profiles).
    fn is_legacy_cgroup_mode(&self) -> bool {
        self.spec
            .annotations()
            .as_ref()
            .and_then(|anno| anno.get(ANNO_CGROUP_MODE))
            .map(|v| v.trim() == "legacy")
            .unwrap_or(false)
    }

    /// Enable the default ivshmem backend at `/dev/shm/ivshmem-{sandbox_id}`.
    fn enable_default_ivshmem(vc: &mut VmConfig, sandbox_id: &str) -> CResult<()> {
        let path = Utils::ivshmem_path(sandbox_id)?;
        Utils::create_ivshmem_file(&path, IVSHMEM_DEFAULT_SIZE)?;
        vc.enable_ivshmem(path, IVSHMEM_DEFAULT_SIZE);
        Ok(())
    }

    /// Build restore-time ivshmem config with the default backend path.
    fn default_ivshmem_config(sandbox_id: &str) -> CResult<IvshmemConfig> {
        let path = Utils::ivshmem_path(sandbox_id)?;
        Ok(IvshmemConfig {
            path,
            size: IVSHMEM_DEFAULT_SIZE,
        })
    }

    /// Ensure the default ivshmem backend file exists before restore.
    fn ensure_ivshmem_file(sandbox_id: &str) -> CResult<()> {
        let path = Utils::ivshmem_path(sandbox_id)?;
        match stdfs::metadata(&path) {
            Ok(_) => Ok(()),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                Utils::create_ivshmem_file(&path, IVSHMEM_DEFAULT_SIZE)
            }
            Err(e) => Err(format!(
                "failed to stat ivshmem file {}: {}",
                path.display(),
                e
            )),
        }
    }

    fn by_snapshot(&self) -> bool {
        let anno = self.spec.annotations().as_ref().unwrap();
        if anno.contains_key(config::ANNO_SNAPSHOT_DISABLE) {
            return false;
        }

        if let Some(proc) = self.spec.process() {
            if proc.selinux_label().is_some() && !proc.selinux_label().clone().unwrap().is_empty() {
                return false;
            }
        }

        !self.conf.app_snapshot_create
    }
    async fn start_vm(&mut self, trace: &Trace) -> CResult<bool> {
        infof!(self.log, "start vm start");
        {
            let mut ch = self.ch.as_mut().unwrap().lock().await;
            trace
                .start(telemetry::SPAN_LAUNCH_VMM)
                .run(ch.launch_vmm())
                .await?;
        }
        let mut snapshot = false;

        if self.by_snapshot() {
            match self.restore_vm(trace).await {
                Ok(_) => {
                    snapshot = true;
                    if self.conf.app_snapshot_restore {
                        return Ok(snapshot);
                    }
                }
                Err(e) => {
                    errf!(self.log, "restore vm failed:{}", e);
                    if self.conf.app_snapshot_restore {
                        return Err(format!("app snapshot restore vm failed:{}", e));
                    }
                }
            }
        } else if self.conf.app_snapshot_restore {
            return Err(
                "app snapshot restore requested but snapshot is unavailable on this node \
                 (cube.snapshot.disable set or selinux label set)"
                    .to_string(),
            );
        }

        if snapshot {
            let ch = self.ch.as_mut().unwrap().lock().await;
            Self::wait_vsock_ready(&ch, &self.log).await?;
        } else {
            self.boot_vm(trace).await?;
        }
        Ok(snapshot)
    }

    async fn boot_vm(&mut self, trace: &Trace) -> CResult<()> {
        let pending = self.collect_cold_boot_rootfs_resizes()?;
        let config = trace
            .start(telemetry::SPAN_PREPARE_RESOURCE)
            .run(self.prepare_resource())
            .await?;
        {
            let mut ch = self.ch.as_mut().unwrap().lock().await;
            trace
                .start(telemetry::SPAN_BOOT_VM)
                .run(async {
                    ch.create_vm(&config).await?;
                    ch.boot_vm().await?;
                    Self::wait_vsock_ready(&ch, &self.log).await
                })
                .await?;
        }
        self.conf.vm_res.snap_cpu = self.conf.vm_res.cpu;
        self.conf.vm_res.snap_memory = self.conf.vm_res.memory;
        self.pending_rootfs_resizes = pending;
        Ok(())
    }

    async fn wait_vsock_ready(ch: &CH::CubeHypervisor, log: &Log) -> CResult<()> {
        let start = Instant::now();
        let ev = ch
            .wait_notify(Duration::from_nanos(1000 * 1000 * 1000 * 10 as u64))
            .await?;

        if CH::NotifyEvent::VsockServerReady != ev {
            return Err(format!(
                "Not an expected event, expected:{:?}, actual:{:?}",
                CH::NotifyEvent::VsockServerReady,
                ev
            ));
        }
        let duration = start.elapsed().as_millis();
        infof!(log, "vm ready, vsock is listening, cost:{}", duration);
        Ok(())
    }

    /// Host-side device bindings for a restore, from the live sandbox config.
    /// Snapshot metadata alignment and validation stay with the callers.
    fn build_host_restore_config(
        &self,
        source_url: PathBuf,
        memory_vol_url: Option<String>,
        pmems: &[Pmem],
    ) -> CResult<RestoreConfig> {
        let enable_ivshmem = self.is_ivshmem_enabled();
        if enable_ivshmem {
            Self::ensure_ivshmem_file(&self.id)?;
        }

        let mut fss = vec![];
        if let Some(fs) = self.conf.fs.as_ref() {
            fss.push(Utils::restore_fs_configs(fs));
        }
        fss.extend(Utils::restore_virtiofs_configs(&self.conf.virtiofs));
        let nets = Utils::restore_nets_config(&self.conf.net.interfaces)?;
        let disks = Utils::restore_disks_config(&self.conf.disk);
        // Always rebuild builtin pmem0/pmem1 then append business pmems (order is guest device order).
        let mut pmems_cfg =
            VmConfig::builtin_pmems(&self.conf.os_image_path, &self.conf.agent_path);
        pmems_cfg.extend(Utils::restore_pmems_config(pmems));
        let vsock = Utils::gen_vsock_config(&self.id);

        Ok(RestoreConfig {
            source_url,
            fs: Some(fss),
            net: Some(nets),
            disks: Some(disks),
            pmem: Some(pmems_cfg),
            vsock: Some(vsock),
            memory_vol_url,
            ivshmem: if enable_ivshmem {
                Some(Self::default_ivshmem_config(&self.id)?)
            } else {
                None
            },
            ..Default::default()
        })
    }

    /// Merge the caller's rollback deltas onto the live host bindings. The
    /// caller must supply the new rootfs disks: falling back to the live disks
    /// would attach the restored memory to the active rootfs.
    fn merge_rollback_restore_config(&self, caller: RestoreConfig) -> CResult<RestoreConfig> {
        let Some(disks) = caller.disks.as_ref().filter(|disks| !disks.is_empty()) else {
            return Err(
                "rollback restore_config.disks is required and must be non-empty".to_string(),
            );
        };
        if disks.iter().any(|disk| {
            disk.id
                .as_deref()
                .map(str::trim)
                .map_or(true, str::is_empty)
                || disk
                    .path
                    .as_ref()
                    .map_or(true, |path| path.as_os_str().is_empty())
        }) {
            return Err(
                "rollback restore_config.disks entry requires non-empty id and path".to_string(),
            );
        }
        if disks.iter().any(|disk| {
            disk.id
                .as_deref()
                .and_then(|id| id.trim().strip_prefix("disk-"))
                .and_then(|raw| raw.parse::<usize>().ok())
                .map_or(true, |idx| idx >= self.conf.disk.len())
        }) {
            return Err(format!(
                "rollback restore_config.disks id must be disk-<0..{}>",
                self.conf.disk.len()
            ));
        }
        if caller
            .memory_vol_url
            .as_deref()
            .is_some_and(|url| url.trim().is_empty())
        {
            return Err("rollback restore_config.memory_vol_url must not be empty".to_string());
        }

        let mut base = self.build_host_restore_config(
            caller.source_url.clone(),
            caller.memory_vol_url.clone(),
            &self.conf.pmem,
        )?;
        base.disks = caller.disks;
        base.prefault = caller.prefault;
        base.dirty_log = caller.dirty_log;
        base.net = caller.net.or(base.net);
        base.fs = caller.fs.or(base.fs);
        base.pmem = caller.pmem.or(base.pmem);
        base.vsock = caller.vsock.or(base.vsock);
        base.ivshmem = caller.ivshmem.or(base.ivshmem);
        Ok(base)
    }

    /// Read-only check of the snapshot the VMM will consume.
    fn validate_rollback_snapshot(config: &RestoreConfig) -> CResult<()> {
        let source_url = config
            .source_url
            .to_str()
            .ok_or("rollback restore_config.source_url is not valid UTF-8")?;
        let snapshot_dir =
            PathBuf::from(source_url.strip_prefix("file://").ok_or_else(|| {
                format!("rollback source_url must be a file:// URL: {}", source_url)
            })?);
        if !snapshot_dir.is_dir() {
            return Err(format!(
                "rollback snapshot directory does not exist: {}",
                snapshot_dir.display()
            ));
        }
        for name in ["config.json", "state.json"] {
            let path = snapshot_dir.join(name);
            if !path.is_file() {
                return Err(format!(
                    "rollback snapshot file is missing: {}",
                    path.display()
                ));
            }
        }
        let config_path = snapshot_dir.join("config.json");
        let bytes = stdfs::read(&config_path).map_err(|e| {
            format!(
                "read rollback snapshot config {}: {}",
                config_path.display(),
                e
            )
        })?;
        let snapshot: SnapshotDisks = serde_json::from_slice(&bytes).map_err(|e| {
            format!(
                "parse rollback snapshot config {}: {}",
                config_path.display(),
                e
            )
        })?;
        let target_ids: HashSet<&str> = snapshot
            .disks
            .iter()
            .filter_map(|disk| disk.id.as_deref())
            .collect();
        for disk in config.disks.iter().flatten() {
            let id = disk.id.as_deref().unwrap_or_default();
            if !target_ids.contains(id) {
                return Err(format!(
                    "rollback disk id {} is not present in snapshot config",
                    id
                ));
            }
        }
        Ok(())
    }

    /// Destroy any VM first: `destroy_guest_and_vm` skips cleanup for `Exited`,
    /// so entering that state must never leave a running VM behind.
    async fn teardown_vm_and_mark_exited(&mut self, exit_code: u32) {
        if let Err(e) = self.delete_vm().await {
            errf!(
                self.log,
                "best-effort delete_vm failed during teardown: {}",
                e
            );
        }
        let _ = self.disconnect_agent().await;
        *self.exit_info.lock().await = Some((exit_code, Utc::now()));
        let mut state = self.state.lock().await;
        *state = SandBoxState::Exited;
    }

    async fn restore_vm(&mut self, trace: &Trace) -> CResult<()> {
        self.pending_rootfs_resizes.clear();
        let stage = trace.start(telemetry::SPAN_PREPARE_SNAPSHOT);
        let (align_pmem, config, pending_resizes) = stage
            .run(async {
                let snap_cpu = self.conf.vm_res.effective_snap_cpu();
                let snap_mem = self.conf.vm_res.effective_snap_memory();
                let ss_file =
                    SnapshotInfo::load(self.conf.snapshot_base.as_str(), snap_cpu, snap_mem)?;

                let mut ss_req = SnapshotInfo::new_with_limits(
                    snap_cpu,
                    self.conf.vm_res.effective_max_cpu(),
                    snap_mem,
                    self.conf.vm_res.effective_max_memory(),
                );
                ss_req.set_image_version_for_path(self.conf.os_image_path.as_str())?;
                ss_req.set_agent_version(self.conf.agent_path.as_str())?;
                ss_req.set_kernel_version(self.conf.kernel.as_str())?;
                ss_req.set_disks(&self.conf.disk);

                let align_pmem = ss_file.align_pmems(&self.conf.pmem);
                ss_req.set_pmems(&align_pmem);

                //ss_file must be treated as a self object.
                let resizable_disks: Vec<bool> =
                    self.conf.disk.iter().map(|d| d.need_resize).collect();
                let resized_indices = ss_file
                    .eq_for_restore(&ss_req, &resizable_disks)
                    .map_err(|e| format!("snapshot metadata not match:{}", e))?;
                let pending_resizes = self.collect_pending_rootfs_resizes(&resized_indices)?;

                let snapshot =
                    Utils::get_snapshot_dir(self.conf.snapshot_base.as_str(), snap_cpu, snap_mem);
                infof!(self.log, "snapshot dir:{}", snapshot.clone());
                let restore_memory_vol_url = self.conf.snapshot_memory_vol_url.clone();
                let config = self.build_host_restore_config(
                    PathBuf::from(snapshot),
                    restore_memory_vol_url,
                    &align_pmem,
                )?;

                Ok::<_, String>((align_pmem, config, pending_resizes))
            })
            .await?;

        let add_missing_virtiofs = !self.guest_mount_restore();
        let fs_configs = Utils::restore_virtiofs_configs(&self.conf.virtiofs);
        self.pending_rootfs_resizes = pending_resizes;
        let ch = self.ch.as_mut().unwrap().lock().await;
        trace
            .start(telemetry::SPAN_RESTORE_VM)
            .run(ch.restore_vm(config))
            .await?;

        // Restore only reconnects the backends of virtiofs devices that
        // already exist in the snapshot; it never creates new ones. A guest
        // restored from a template therefore has none of this sandbox's
        // devices, so hot-add them (the guest enumerates them via ACPI)
        // before the agent mounts them by tag. Pause resume and FromSnap
        // keep the devices from their own snapshot and skip this.
        if add_missing_virtiofs {
            let mut added = Vec::new();
            for fs_config in fs_configs {
                let id = fs_config.id.clone().unwrap_or_default();
                match ch.add_fs(fs_config).await {
                    Ok(bdf) => added.push((id, bdf)),
                    Err(e) if e.contains("IdentifierNotUnique") || e.contains("not unique") => {
                        debugf!(self.log, "virtiofs already in restored vm:{}", id);
                    }
                    Err(e) => {
                        return Err(format!("add virtiofs {} after restore failed:{}", id, e));
                    }
                }
            }
            drop(ch);
            for (id, bdf) in added {
                if let Some(fs) = self.conf.virtiofs.iter_mut().find(|fs| fs.id == id) {
                    fs.pci_bdf = bdf;
                }
            }
        }
        /*
        let ev = ch
            .wait_notify(Duration::from_nanos(self.ctx.timeout_nano as u64))
            .await?;
        if CH::NotifyEvent::RestoreReady != ev {
            return Err(format!(
                "Not an expected event, expected:{:?}, actual:{:?}",
                CH::NotifyEvent::RestoreReady,
                ev
            ));
        }*/

        //update pmem seq, must occur after successful restore
        self.conf.pmem = align_pmem;
        let mut pmem_path_map = HashMap::new();
        for (i, p) in self.conf.pmem.iter().enumerate() {
            pmem_path_map.insert(p.file.clone(), i as u32);
        }
        self.conf.pmem_path_map = pmem_path_map;
        Ok(())
    }

    pub async fn create_container(
        &mut self,
        id: String,
        spec: Spec,
        info: ContainerInfo,
        trace: &Trace,
    ) -> CResult<()> {
        let mut containers = self.containers.lock().await;
        if containers.contains_key(&id) {
            return Err(format!("container {} already exists", id.clone()));
        }
        let client = self.client.as_ref().unwrap();
        let mut c: Container = Container::new(
            self.id.clone(),
            id.clone(),
            spec,
            client.clone(),
            self.log.clone(),
            self.conf.clone(),
            info,
            self.tx_containerd.clone(),
            self.app_snapshot_create(),
        )?;
        c.create_container(trace).await?;
        // One place for every start that does not already have the mounts in
        // guest memory: pause/resume and FromSnap return before any RPC.
        // On a template restore the agent keeps the snapshot container id and
        // does not register the new task id, so mount into the guest id.
        self.mount_configured_virtiofs(c.guest_id()).await?;
        containers.insert(id, c);

        Ok(())
    }

    /// Bind each `cube.virtiofs` mount into the container. Devices were created
    /// with the VM; this only performs the guest mount and open_tree.
    async fn mount_configured_virtiofs(&self, container_id: &str) -> CResult<()> {
        if self.guest_mount_restore() {
            return Ok(());
        }
        let Some(client) = self.client.as_ref() else {
            if self.conf.virtiofs.iter().any(|fs| !fs.mounts.is_empty()) {
                return Err("agent client is None".to_string());
            }
            return Ok(());
        };
        let agent_client = client.lock().await.clone();
        for fs in &self.conf.virtiofs {
            for m in &fs.mounts {
                let req = agent::MountVirtioFsRequest {
                    container_id: container_id.to_string(),
                    tag: fs.id.clone(),
                    mount_point: m.container_path.clone(),
                    read_only: m.read_only,
                    pci_addr: fs.pci_bdf.clone(),
                    ..Default::default()
                };
                let ctx = context::with_timeout(5 * 1000 * 1000 * 1000);
                agent_client.mount_virtio_fs(ctx, &req).await.map_err(|e| {
                    format!(
                        "mount virtiofs {} at {} failed:{}",
                        fs.id, m.container_path, e
                    )
                })?;
            }
        }
        Ok(())
    }

    pub async fn start_container(&mut self, id: &String, trace: &Trace) -> Result<()> {
        let mut containers = self.containers.lock().await;
        let container = match containers.get_mut(id) {
            Some(c) => c,
            None => return Err(Error::NotFoundError(format!("not found container:{}", id))),
        };
        container
            .start_container(trace)
            .await
            .map_err(|e| Error::Other(e.to_string()))?;
        Ok(())
    }

    pub async fn kill_container(&self, id: &String, exec_id: &String, sig: u32) -> Result<()> {
        let mut containers = self.containers.lock().await;
        let container = containers.get_mut(id);
        if container.is_none() {
            return Err(Error::NotFoundError(format!("not found container:{}", id)));
        }

        container.unwrap().signal_container(exec_id, sig).await
    }

    pub async fn close_io(&self, id: &String, exec_id: &String) -> Result<()> {
        let mut containers = self.containers.lock().await;
        let container = containers.get_mut(id);
        if container.is_none() {
            return Err(Error::NotFoundError(format!("not found container:{}", id)));
        }

        container.unwrap().close_io(exec_id).await
    }

    pub async fn resize_pty(
        &self,
        id: &String,
        exec_id: &String,
        height: u32,
        width: u32,
    ) -> Result<()> {
        let mut containers = self.containers.lock().await;
        let container = containers.get_mut(id);
        if container.is_none() {
            return Err(Error::NotFoundError(format!("not found container:{}", id)));
        }

        container.unwrap().resize_pty(exec_id, height, width).await
    }

    pub async fn delete_container(&mut self, id: &String) -> Result<(u32, DateTime<Utc>)> {
        let mut container = {
            let mut containers = self.containers.lock().await;
            match containers.get_mut(id) {
                Some(c) => c.clone(),
                None => {
                    let should_clean = id == &self.id && !self.conf.app_snapshot_create;
                    drop(containers);
                    if should_clean {
                        crate::container::remove_sandbox_log_dir(&self.id, &self.log).await;
                    }
                    // Keep NotFound: cubelet already treats it as success on
                    // destroy. Changing the RPC contract is out of scope.
                    return Err(Error::NotFoundError(format!("not found container:{}", id)));
                }
            }
        };
        let (code, tm) = container
            .destroy_container()
            .await
            .map_err(|e| Error::Other(format!("{}", e)))?;

        {
            let mut containers = self.containers.lock().await;
            if containers.remove(id).is_none() {
                warnf!(self.log, "remove container:{} failed from map", id);
            }
        }
        // Live Task.Delete. Crash leftover is cleaned by the delete subcommand
        // (`clean_sandbox_resource`). Pause-to-snapshot returns before here.
        if id == &self.id && !self.conf.app_snapshot_create {
            crate::container::remove_sandbox_log_dir(&self.id, &self.log).await;
        }
        Ok((code, tm))
    }

    pub fn pid(&self) -> u32 {
        self.pid
    }

    pub async fn get_container_info(&self, id: &String, exec_id: &String) -> Result<ContainerInfo> {
        let containers = self.containers.lock().await;
        let ci = match containers.get(id) {
            Some(c) => c.get_container_info(exec_id).await,
            None => return Err(Error::NotFoundError(format!("not found container:{}", id))),
        };
        ci
    }

    async fn guest_container_id(&self, id: &str) -> Result<String> {
        let containers = self.containers.lock().await;
        containers
            .get(id)
            .ok_or_else(|| Error::NotFoundError(format!("not found container:{}", id)))
            .map(Container::get_id)
    }

    pub async fn stats_container(&self, id: &str) -> Result<agent::StatsContainerResponse> {
        let guest_container_id = self.guest_container_id(id).await?;
        let client = self
            .client
            .as_ref()
            .ok_or_else(|| Error::Other("guest agent is not connected".to_string()))?
            .lock()
            .await;
        let req = agent::StatsContainerRequest {
            container_id: guest_container_id,
            ..Default::default()
        };

        client
            .stats_container(self.ctx.clone(), &req)
            .await
            .map_err(|e| Error::Other(format!("StatsContainer failed for {}: {}", id, e)))
    }

    pub async fn wait_container(&self, id: &String, exec_id: &str) -> Result<(u32, DateTime<Utc>)> {
        let mut cid = exec_id.to_owned();
        if cid.is_empty() {
            cid = id.clone();
        }
        let mut container = {
            let mut containers = self.containers.lock().await;
            match containers.get_mut(id) {
                Some(c) => c.clone(),
                None => return Err(Error::NotFoundError(format!("not found container:{}", id))),
            }
        };
        container.wait_container(&cid).await
    }

    pub async fn exec_container(
        &self,
        id: &String,
        exec_id: &String,
        tty: Tty,
        proc: Process,
    ) -> Result<()> {
        let mut containers = self.containers.lock().await;
        if let Some(c) = containers.get_mut(id) {
            return c
                .create_exec(exec_id, tty, proc)
                .await
                .map_err(|e| Error::Other(e.to_string()));
        }
        Err(Error::NotFoundError(format!("not found container:{}", id)))
    }

    pub async fn start_exec(&self, id: &String, exec_id: &String) -> Result<()> {
        let mut containers = self.containers.lock().await;
        if let Some(c) = containers.get_mut(id) {
            return c.start_exec(exec_id).await;
        }
        Err(Error::NotFoundError(format!("not found container:{}", id)))
    }

    pub async fn delete_exec(
        &mut self,
        id: &String,
        exec_id: &String,
    ) -> Result<(u32, DateTime<Utc>)> {
        let mut containers = self.containers.lock().await;
        if let Some(c) = containers.get_mut(id) {
            return c
                .destroy_exec(exec_id)
                .await
                .map_err(|e| Error::Other(e.to_string()));
        }
        Err(Error::NotFoundError(format!("not found container:{}", id)))
    }
    pub async fn update_container(&mut self, id: &String, res: &LinuxResources) -> Result<()> {
        let mut containers = self.containers.lock().await;
        if let Some(c) = containers.get_mut(id) {
            return c.update(res).await.map_err(|e| Error::Other(e.to_string()));
        }
        Err(Error::NotFoundError(format!("not found container:{}", id)))
    }

    pub async fn update_sandbox(&mut self, annotation: &HashMap<String, String>) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;

        //set fs
        let anno = annotation.get(ANNO_VMM_FS);
        if let Some(anno) = anno {
            let fs = Utils::anno_to_obj::<Fs>(anno)?;

            let mut fs_config = FsConfig {
                id: Some(VIRTIO_FS_ID.to_string()),
                tag: VIRTIO_FS_TAG.to_string(),
                backendfs_config: fs.backendfs_config.clone(),
                ..Default::default()
            };
            //shit:merge the two allow dirs
            //todo:test
            if fs_config.backendfs_config.is_some()
                && fs_config
                    .backendfs_config
                    .as_ref()
                    .unwrap()
                    .allowed_dirs
                    .is_none()
            {
                let mut merge = HashSet::new();
                merge.extend(
                    fs_config
                        .backendfs_config
                        .as_ref()
                        .unwrap()
                        .allowed_dirs
                        .clone()
                        .unwrap(),
                );
                if self.conf.fs.is_some()
                    && self.conf.fs.as_mut().unwrap().backendfs_config.is_some()
                    && self
                        .conf
                        .fs
                        .as_mut()
                        .unwrap()
                        .backendfs_config
                        .as_ref()
                        .unwrap()
                        .allowed_dirs
                        .is_some()
                {
                    merge.extend(
                        self.conf
                            .fs
                            .as_mut()
                            .unwrap()
                            .backendfs_config
                            .as_ref()
                            .unwrap()
                            .allowed_dirs
                            .clone()
                            .unwrap(),
                    );
                }
                fs_config.backendfs_config.as_mut().unwrap().allowed_dirs =
                    Some(merge.into_iter().collect());
            }
            ch.set_fs(fs_config).await?;
        }

        //add disk
        if let Some(anno) = annotation.get(device::ANNO_VFIO_DISK) {
            let devs = Utils::anno_to_obj::<Vec<device::Device>>(anno)?;
            for dev in &devs {
                let config = DeviceConfig {
                    path: PathBuf::from(dev.sysfs_dev.clone()),
                    id: Some(dev.id.clone()),
                    ..Default::default()
                };
                ch.add_dev(config).await?;
            }
        }

        //remove disk
        if let Some(anno) = annotation.get(device::ANNO_VFIO_DISK_RM) {
            let devs = Utils::anno_to_obj::<Vec<device::Device>>(anno)?;
            for dev in &devs {
                let config = VmRemoveDeviceData { id: dev.id.clone() };
                ch.remove_dev(config).await?;
            }
        }

        Ok(())
    }

    /// Hot-add a virtiofs share to the running sandbox and mount it into a
    /// container. Entry point of the shim extension service
    /// (see protoc/protos/shim_ext.proto).
    ///
    /// Callers serialize against VM lifecycle transitions (`PauseToSnapshot`,
    /// `SnapshotCapture`, `RollbackSnapshot`, `Shutdown`) and concurrent
    /// hotplug calls via `TaskService::lifecycle_lock`, so `sandbox` is only
    /// locked for brief in-memory reads/updates and never held across VMM or
    /// guest agent RPCs (keeping `state`, `stats`, `exec`, `wait`, etc. free).
    pub async fn hotplug_virtiofs(
        sandbox: &Arc<Mutex<Self>>,
        req: &protoc::shim_ext::HotplugVirtioFsRequest,
    ) -> CResult<String> {
        let tag = match super::virtiofs_tag::resolve_virtiofs_tag(req.tag.trim()) {
            Ok(tag) => tag,
            Err(e) => {
                return Err(capabilities::coded_hotplug(
                    capabilities::ERR_HOTPLUG_INVALID_ARGUMENT,
                    e,
                ))
            }
        };
        if req.shared_dir.trim().is_empty() {
            return Err(capabilities::coded_hotplug(
                capabilities::ERR_HOTPLUG_INVALID_ARGUMENT,
                "shared_dir is empty",
            ));
        }
        if !valid_container_mount_path(&req.mount_path) {
            return Err(capabilities::coded_hotplug(
                capabilities::ERR_HOTPLUG_INVALID_ARGUMENT,
                format!(
                    "mount_path must be an absolute path below /: {:?}",
                    req.mount_path
                ),
            ));
        }

        let backend = Self::hotplug_backend_config(req)?;

        // Short critical section #1: check sandbox state and existing virtiofs
        // table, then clone the VMM/agent handles and drop `sandbox` before I/O.
        let (existing_bdf, ch, client, log) = {
            let sb = sandbox.lock().await;
            let existing_bdf = sb
                .check_hotplug_virtiofs_ready(&tag, &req.shared_dir, req.read_only)
                .await?;
            let ch = sb
                .ch
                .as_ref()
                .ok_or_else(|| {
                    capabilities::coded_hotplug(
                        capabilities::ERR_HOTPLUG_UNAVAILABLE,
                        "hypervisor is None",
                    )
                })?
                .clone();
            let client = sb
                .client
                .as_ref()
                .ok_or_else(|| {
                    capabilities::coded_hotplug(
                        capabilities::ERR_HOTPLUG_UNAVAILABLE,
                        "agent client is None",
                    )
                })?
                .clone();
            (existing_bdf, ch, client, sb.log.clone())
        };

        // Hot-add the PCI device outside `sandbox` lock unless a previous call
        // already registered `tag`. A device created by this call is removed
        // again if the guest mount fails. A reused device is left in place.
        let added_now = existing_bdf.is_none();
        let pci_addr = match existing_bdf {
            Some(bdf) => bdf,
            None => {
                let fs_config = FsConfig {
                    id: Some(tag.clone()),
                    tag: tag.clone(),
                    num_queues: 1,
                    queue_size: 1024,
                    backendfs_config: Some(backend.clone()),
                    ..Default::default()
                };
                let bdf = ch.lock().await.add_fs(fs_config).await.map_err(|e| {
                    capabilities::coded_hotplug(
                        capabilities::ERR_HOTPLUG_DEVICE_FAILED,
                        format!("hot-add virtiofs {} failed:{}", tag, e),
                    )
                })?;

                // Short critical section #2: remember the device in this process
                // so a pause or snapshot taken before the shim exits still
                // sees it. The annotation is not updated. The next shim
                // rebuilds the list from `cube.virtiofs.volumes`.
                {
                    let mut sb = sandbox.lock().await;
                    sb.conf.virtiofs.push(config::VirtioFs {
                        id: tag.clone(),
                        pci_bdf: bdf.clone(),
                        backendfs_config: Some(backend),
                        mounts: Vec::new(),
                        ..Default::default()
                    });
                }
                infof!(
                    log,
                    "virtiofs hot-added tag:{} bdf:{} dir:{}",
                    tag,
                    bdf,
                    req.shared_dir
                );
                bdf
            }
        };

        // Clone `AgentServiceClient` and release `client` mutex immediately so
        // concurrent `stats` / `exec` / `wait` RPCs are not blocked either.
        let agent_client = client.lock().await.clone();
        let agent_req = agent::MountVirtioFsRequest {
            container_id: req.container_id.clone(),
            tag: tag.clone(),
            mount_point: req.mount_path.clone(),
            read_only: req.read_only,
            pci_addr,
            ..Default::default()
        };
        let ctx = context::with_timeout(25 * 1000 * 1000 * 1000);
        if let Err(e) = agent_client.mount_virtio_fs(ctx, &agent_req).await {
            if added_now {
                {
                    let mut sb = sandbox.lock().await;
                    sb.conf.virtiofs.retain(|fs| fs.id != tag);
                }
                if let Err(remove_err) = ch.lock().await.remove_device(&tag).await {
                    errf!(
                        log,
                        "roll back hot-added virtiofs {} failed:{}",
                        tag,
                        remove_err
                    );
                }
            }
            return Err(capabilities::coded_hotplug(
                capabilities::ERR_HOTPLUG_MOUNT_FAILED,
                format!("agent mount virtiofs {} failed:{}", tag, e),
            ));
        }

        Ok(Utils::virtiofs_guest_base(tag))
    }

    fn hotplug_backend_config(
        req: &protoc::shim_ext::HotplugVirtioFsRequest,
    ) -> CResult<BackendFsConfig> {
        let cache = match req.cache.trim().to_ascii_lowercase().as_str() {
            "" | "auto" => 0, // BACKEND_FS_CACHE_AUTO
            "always" => 1,    // BACKEND_FS_CACHE_ALWAYS
            "none" => 3,      // BACKEND_FS_CACHE_NONE
            other => {
                return Err(capabilities::coded_hotplug(
                    capabilities::ERR_HOTPLUG_INVALID_ARGUMENT,
                    format!("invalid cache {:?} (want auto|always|none)", other),
                ));
            }
        };
        Ok(BackendFsConfig {
            shared_dir: req.shared_dir.clone(),
            read_only: req.read_only,
            cache,
            writeback: req.writeback && !req.read_only,
            no_readdirplus: req.no_readdirplus,
            xattr: req.xattr,
            killpriv_v2: req.xattr,
            thread_pool_size: req.thread_pool_size as usize,
            ..Default::default()
        })
    }

    async fn check_hotplug_virtiofs_ready(
        &self,
        tag: &str,
        shared_dir: &str,
        read_only: bool,
    ) -> CResult<Option<String>> {
        if !self.inited || !self.normal().await {
            return Err(capabilities::coded_hotplug(
                capabilities::ERR_HOTPLUG_NOT_RUNNING,
                "sandbox not running",
            ));
        }
        if self.snapshot_is_frozen().await || self.fork_snapshot_active().await {
            return Err(capabilities::coded_hotplug(
                capabilities::ERR_HOTPLUG_FROZEN,
                "sandbox is frozen for snapshot",
            ));
        }
        let existing = self.conf.virtiofs.iter().find(|fs| fs.id == tag).map(|fs| {
            let (dir, backend_ro) = fs
                .backendfs_config
                .as_ref()
                .map(|c| (c.shared_dir.as_str(), c.read_only))
                .unwrap_or(("", false));
            (dir, backend_ro, fs.pci_bdf.clone())
        });
        match existing {
            Some((dir, backend_ro, bdf)) if dir == shared_dir => {
                if backend_ro && !read_only {
                    return Err(capabilities::coded_hotplug(
                        capabilities::ERR_HOTPLUG_CONFLICT,
                        format!(
                            "virtiofs tag {} is shared read-only on host, cannot mount read-write",
                            tag
                        ),
                    ));
                }
                Ok(Some(bdf))
            }
            Some((dir, _, _)) => Err(capabilities::coded_hotplug(
                capabilities::ERR_HOTPLUG_CONFLICT,
                format!(
                    "virtiofs tag {} already shares {:?}, cannot re-share {:?}",
                    tag, dir, shared_dir
                ),
            )),
            None => Ok(None),
        }
    }

    async fn add_device(&mut self) -> CResult<()> {
        let ch = self.ch.as_mut().unwrap().lock().await;

        for dev in &self.conf.vfio_nets {
            let config = DeviceConfig {
                path: PathBuf::from(dev.sysfs_dev.clone()),
                id: Some(dev.id.clone()),
                ..Default::default()
            };
            ch.add_dev(config).await?;
        }

        for dev in &mut self.conf.vfio_disks {
            let config = DeviceConfig {
                path: PathBuf::from(dev.sysfs_dev.clone()),
                id: Some(dev.id.clone()),
                ..Default::default()
            };
            dev.guest_pci = ch.add_dev(config).await?;
        }

        Ok(())
    }

    pub async fn create_snapshot(
        &self,
        snapshot_path: &str,
        snapshot_type: SnapshotType,
    ) -> CResult<()> {
        let ch = self.ch.as_ref().unwrap().lock().await;
        ch.pause_vm().await?;
        ch.snapshot_vm(format!("file://{}", snapshot_path).as_str(), snapshot_type)
            .await?;
        ch.resume_vm().await
    }

    /// Capture a reusable snapshot while leaving this MicroVM frozen for
    /// Cubelet's rootfs CoW snapshot. The shim retains a bounded recovery path
    /// if Cubelet exits before sending SnapshotResume.
    pub async fn capture_snapshot_frozen(
        &mut self,
        snapshot_id: &str,
        spec_dir: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
        mode: SnapshotMode,
        rootfs_host_path: Option<&str>,
    ) -> CResult<()> {
        if snapshot_id.is_empty() || !std::path::Path::new(spec_dir).is_absolute() {
            return Err("snapshot id and absolute destination are required".into());
        }
        if !self.normal().await
            || matches!(
                &*self.snapshot_frozen.lock().await,
                SnapshotFreezeState::Frozen { .. }
            )
            || self.fork_snapshot_active().await
        {
            return Err("sandbox is not available for snapshot capture".into());
        }
        if !mode.has_memory() && memory_vol_url.is_some() {
            return Err("filesystem-only snapshot must not carry a memory volume".into());
        }

        let ch = self.ch.as_ref().ok_or("hypervisor is unavailable")?.clone();
        // Every deterministic precondition is checked before the recovery
        // window is armed: only the freeze itself may leave the guest in a
        // state that has to be released.
        let hold = match mode {
            SnapshotMode::Full => SnapshotHold::VmPaused,
            SnapshotMode::FsOnly => {
                let mount_point = self.rootfs_guest_mount_point(rootfs_host_path)?;
                // Checks run before the VM is touched.
                self.ensure_filesystem_freeze_supported().await?;
                SnapshotHold::Rootfs { mount_point }
            }
        };

        // Arm the recovery window before touching the guest.
        *self.snapshot_frozen.lock().await = SnapshotFreezeState::Frozen {
            id: snapshot_id.to_string(),
            deadline: Instant::now() + Duration::from_secs(300),
            hold: hold.clone(),
        };
        self.arm_snapshot_recovery(snapshot_id, ch.clone());
        let hold_result = match &hold {
            SnapshotHold::VmPaused => ch.lock().await.pause_vm().await,
            SnapshotHold::Rootfs { mount_point } => self.freeze_rootfs(mount_point).await,
        };
        if let Err(error) = hold_result {
            let released = match &hold {
                // A failed pause leaves no disk frozen.
                SnapshotHold::VmPaused => true,
                SnapshotHold::Rootfs { mount_point } => {
                    // Only a successful thaw proves the guest is writable again.
                    self.thaw_rootfs(mount_point).await.is_ok()
                }
            };
            self.snapshot_frozen.lock().await.failed_hold(released);
            if !released {
                // The caller must treat this sandbox as failed; the recovery
                // task owns the disk from here.
                return Err(format!(
                    "{ERR_FREEZE_FAILED}: {error}; disk may still be frozen and thaw failed"
                )
                .into());
            }
            return Err(error);
        }

        let mut snapshot_dir = PathBuf::from(spec_dir);
        snapshot_dir.push("snapshot");
        let capture_result: CResult<()> = async {
            stdfs::create_dir_all(&snapshot_dir).map_err(|e| e.to_string())?;
            let hypervisor = ch.lock().await;
            hypervisor
                .snapshot_vm_with_memory(
                    &format!("file://{}", snapshot_dir.display()),
                    memory_vol_url,
                    snapshot_type,
                    mode.has_memory(),
                )
                .await?;
            // The memory dump can outlast the initial lease. Extend it before
            // releasing the hypervisor lock for metadata I/O.
            if let SnapshotFreezeState::Frozen { id, deadline, .. } =
                &mut *self.snapshot_frozen.lock().await
            {
                if id == snapshot_id {
                    *deadline = Instant::now() + Duration::from_secs(300);
                }
            }
            drop(hypervisor);
            self.store_pause_snapshot_metadata(spec_dir).await
        }
        .await;

        if let Err(capture_error) = capture_result {
            let resume_result = match &hold {
                SnapshotHold::VmPaused => ch.lock().await.resume_vm().await,
                SnapshotHold::Rootfs { mount_point } => self.thaw_rootfs(mount_point).await,
            };
            match resume_result {
                Ok(()) => {
                    *self.snapshot_frozen.lock().await = SnapshotFreezeState::Idle;
                    return Err(capture_error);
                }
                Err(resume_error) => {
                    return Err(format!(
                        "snapshot capture failed: {capture_error}; resume failed: {resume_error}"
                    )
                    .into());
                }
            }
        }
        self.renew_snapshot_frozen(snapshot_id).await?;
        Ok(())
    }

    pub async fn renew_snapshot_frozen(&self, snapshot_id: &str) -> CResult<()> {
        let mut frozen = self.snapshot_frozen.lock().await;
        match &mut *frozen {
            SnapshotFreezeState::Frozen { id, deadline, .. } if id == snapshot_id => {
                *deadline = Instant::now() + Duration::from_secs(30);
                Ok(())
            }
            SnapshotFreezeState::Expired { id } if id == snapshot_id => {
                Err("snapshot freeze lease expired; the shim released the sandbox itself".into())
            }
            _ => Err("snapshot is no longer frozen".into()),
        }
    }

    fn arm_snapshot_recovery(&self, snapshot_id: &str, ch: Arc<Mutex<CH::CubeHypervisor>>) {
        let marker = self.snapshot_frozen.clone();
        let snapshot_id = snapshot_id.to_string();
        let log = self.log.clone();
        let sandbox_id = self.id.clone();
        let client = self.client.clone();
        tokio::spawn(async move {
            let mut failures: u32 = 0;
            loop {
                tokio::time::sleep(SNAPSHOT_RECOVERY_INTERVAL).await;
                // Release the marker lock before the slow thaw RPC so
                // `renew_snapshot_frozen` is not blocked by it.
                let hold = {
                    let frozen = marker.lock().await;
                    match &*frozen {
                        SnapshotFreezeState::Frozen { id, deadline, hold }
                            if id == &snapshot_id =>
                        {
                            if Instant::now() < *deadline {
                                // Cubelet renewed the lease while we were waiting.
                                failures = 0;
                                continue;
                            }
                            hold.clone()
                        }
                        _ => return,
                    }
                };
                let result = match &hold {
                    SnapshotHold::VmPaused => match ch.try_lock() {
                        Ok(hypervisor) => hypervisor.resume_vm().await,
                        Err(_) => continue,
                    },
                    SnapshotHold::Rootfs { mount_point } => {
                        thaw_rootfs_with_reconnect(&sandbox_id, client.as_ref(), mount_point).await
                    }
                };
                match result {
                    Ok(()) => {
                        // The guest is writable again; `Expired` makes
                        // renew/resume fail closed.
                        *marker.lock().await = SnapshotFreezeState::Expired {
                            id: snapshot_id.clone(),
                        };
                        warnf!(
                            log,
                            "snapshot {} auto-released after Cubelet did not resume it",
                            snapshot_id
                        );
                        return;
                    }
                    Err(error) => {
                        failures += 1;
                        if failures < SNAPSHOT_RECOVERY_ATTEMPTS {
                            warnf!(
                                log,
                                "snapshot {} auto-release failed ({}/{}): {}",
                                snapshot_id,
                                failures,
                                SNAPSHOT_RECOVERY_ATTEMPTS,
                                error
                            );
                            continue;
                        }
                        // The guest cannot be released; destroy the VM (the
                        // monitor marks the sandbox Exited).
                        *marker.lock().await = SnapshotFreezeState::Expired {
                            id: snapshot_id.clone(),
                        };
                        errf!(
                            log,
                            "snapshot {} could not be released after {} attempts; destroying the VM: {}",
                            snapshot_id,
                            SNAPSHOT_RECOVERY_ATTEMPTS,
                            error
                        );
                        let _ = ch.lock().await.delete_vm().await;
                        return;
                    }
                }
            }
        });
    }

    pub async fn resume_snapshot_frozen(&mut self, snapshot_id: &str) -> CResult<()> {
        let mut frozen = self.snapshot_frozen.lock().await;
        if !frozen.resume_needed(snapshot_id)? {
            return Ok(());
        }
        let hold = match &*frozen {
            SnapshotFreezeState::Frozen { hold, .. } => hold.clone(),
            _ => return Err("snapshot is no longer frozen".into()),
        };
        match hold {
            SnapshotHold::VmPaused => {
                self.ch
                    .as_ref()
                    .ok_or("hypervisor is unavailable")?
                    .lock()
                    .await
                    .resume_vm()
                    .await?;
            }
            SnapshotHold::Rootfs { mount_point } => {
                self.thaw_rootfs(&mount_point).await?;
            }
        }
        *frozen = SnapshotFreezeState::Idle;
        Ok(())
    }

    /// Resolves the guest mount point of the writable rootfs disk. The caller
    /// passes the host path it created; the shim owns the host->guest index
    /// mapping and never guesses "the first disk".
    fn rootfs_guest_mount_point(&self, host_path: Option<&str>) -> CResult<String> {
        let path =
            host_path.ok_or("rootfs host path is required for a filesystem-only snapshot")?;
        let index = self.conf.disk_path_map.get(path).ok_or_else(|| {
            format!("{ERR_ROOTFS_UNSUPPORTED}: rootfs path {path} is not a blk-cube disk; cannot locate its guest mount")
        })?;
        Ok(Disk::guest_mount_point(*index))
    }

    async fn freeze_rootfs(&self, mount_point: &str) -> CResult<()> {
        let client = self
            .client
            .as_ref()
            .ok_or("agent connection is unavailable; cannot freeze the rootfs")?
            .lock()
            .await
            .clone();
        let req = agent::FreezeRootfsRequest {
            mount_point: mount_point.to_string(),
            ..Default::default()
        };
        // The context is what bounds the call (ttrpc applies its timeout to the
        // response wait); this outer timer is only a backstop, so it must sit
        // above it, never at the same value.
        match tokio::time::timeout(
            FREEZE_CALL_BACKSTOP,
            client.freeze_rootfs(freeze_rpc_context(), &req),
        )
        .await
        {
            Ok(result) => result.map(|_| ()).map_err(|e| {
                format!("{ERR_FREEZE_FAILED}: freeze {mount_point} failed: {e}").into()
            }),
            Err(_) => Err(format!(
                "{ERR_FREEZE_FAILED}: freeze {mount_point} timed out after {}s",
                FREEZE_RPC_TIMEOUT.as_secs()
            )
            .into()),
        }
    }

    /// Asks the guest whether this agent build can freeze a filesystem. The
    /// answer is a property of the agent image, which is independent of the
    /// shim version that passed the Cubelet gate.
    async fn ensure_filesystem_freeze_supported(&self) -> CResult<()> {
        let client = self
            .client
            .as_ref()
            .ok_or_else(|| format!("{ERR_FREEZE_UNSUPPORTED}: agent connection is unavailable"))?
            .lock()
            .await
            .clone();
        let req = agent::GuestDetailsRequest::default();
        // Same budget as freeze/thaw: this probe gates the whole capture, so a
        // short timeout here would report "unsupported" for a guest that is
        // merely slow to answer.
        let details = client
            .get_guest_details(freeze_rpc_context(), &req)
            .await
            .map_err(|e| format!("{ERR_FREEZE_UNSUPPORTED}: get guest details failed: {e}"))?;
        if !details.support_filesystem_freeze {
            return Err(format!(
                "{ERR_FREEZE_UNSUPPORTED}: guest agent does not support filesystem freeze"
            )
            .into());
        }
        Ok(())
    }

    async fn thaw_rootfs(&self, mount_point: &str) -> CResult<()> {
        // A frozen disk must be released even when the cached agent channel
        // died with the connection that froze it; reconnect instead of giving
        // up and leaving the sandbox wedged.
        thaw_rootfs_with_reconnect(&self.id, self.client.as_ref(), mount_point).await
    }

    pub async fn snapshot_is_frozen(&self) -> bool {
        matches!(
            &*self.snapshot_frozen.lock().await,
            SnapshotFreezeState::Frozen { .. }
        )
    }

    pub async fn paused(&self) -> bool {
        let state = self.state.lock().await;
        *state == SandBoxState::Paused
    }

    pub async fn normal(&self) -> bool {
        let state = self.state.lock().await;
        *state == SandBoxState::Normal
    }

    pub async fn exit_info(&self) -> Option<(u32, DateTime<Utc>)> {
        *self.exit_info.lock().await
    }

    pub async fn pause_vm(&mut self) -> CResult<()> {
        // Legacy pausevm path removed; Pause must use PauseToSnapshot
        // (pause_vm_to_snapshot with Cubelet-provided destination + memory vol).
        Err("legacy pausevm is removed; use PauseToSnapshot".into())
    }

    /// Pause the MicroVM into a snapshot at `destination_path`.
    ///
    /// * `destination_path` – host **spec dir** (`…/<snapID>/<N>C<M>M[.tmp]`).
    ///   Hypervisor config/state go under `destination_path/snapshot/`;
    ///   `metadata.json` is written beside it — same layout as CommitSandbox
    ///   so Resume can use `get_snapshot_dir(base, cpu, mem)`.
    /// * `memory_vol_url` – optional CubeCow (or device) URL for memory ranges.
    /// * `snapshot_type` – same Full / Incremental / SoftDirty choice as
    ///   CommitSandbox (`--snapshot-type`).
    ///
    /// On success the MicroVM is deleted (`pause2snapshot`) and state stays
    /// `Paused`. Cubelet then reaps this shim via task Delete. On failure after
    /// entering pause, state becomes `Exited` (not left as misleading `Paused`).
    pub async fn pause_vm_to_snapshot(
        &mut self,
        destination_path: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
        keep_vm: bool,
    ) -> CResult<()> {
        if self.fork_snapshot_active().await {
            return Err("snapshot is in progress".into());
        }
        {
            let mut state = self.state.lock().await;
            if *state != SandBoxState::Normal {
                return Err(format!("sandbox not running").into());
            };

            if self.pause_vm_forbidding().await {
                return Err(capabilities::coded_pause_busy().into());
            }
            *state = SandBoxState::Paused;
        }

        let mut vm_paused = false;
        if let Err(e) = self
            .pause_vm_to_snapshot_inner(
                destination_path,
                memory_vol_url,
                snapshot_type,
                keep_vm,
                &mut vm_paused,
            )
            .await
        {
            if keep_vm && !vm_paused {
                // Failed before the guest was paused (e.g. directory setup):
                // it is still running, so do not report a rollback.
                *self.state.lock().await = SandBoxState::Normal;
                *self.pause_keep_vm.lock().await = None;
                return Err(e);
            }
            if keep_vm {
                // The pause+snapshot API pair leaves the VM paused on failure;
                // resume it before telling Cubelet the pause was rolled back.
                let resume_result = match self.ch.as_ref() {
                    Some(ch) => ch.lock().await.resume_vm().await,
                    None => Err("hypervisor is unavailable".to_string()),
                };
                match resume_result {
                    Ok(()) => {
                        *self.state.lock().await = SandBoxState::Normal;
                        *self.pause_keep_vm.lock().await = None;
                        return Err(capabilities::coded_pause_rolled_back(e).into());
                    }
                    Err(resume_error) => {
                        let msg = format!("{e}; resume failed: {resume_error}");
                        self.teardown_vm_and_mark_exited(EXIT_CODE_255).await;
                        return Err(msg.into());
                    }
                }
            }
            // A failed pause leaves the sandbox unusable (no resume will follow).
            self.teardown_vm_and_mark_exited(EXIT_CODE_255).await;
            return Err(e);
        }
        if keep_vm {
            // Keep the VM and its agent connections alive: Cubelet will either
            // destroy it through Task.Delete (success) or resume it in place
            // through the ShimExt PauseSnapshotResume RPC (failure rollback).
            *self.pause_keep_vm.lock().await =
                Some(Instant::now() + Duration::from_secs(PAUSE_KEEP_VM_LEASE_SECS));
            if let Some(ch) = self.ch.as_ref() {
                self.arm_pause_keep_vm_recovery(ch.clone());
            }
            return Ok(());
        }
        self.stop_log_forward_detached().await;
        // The connections only had to survive the freeze; the VM is gone now,
        // so disarming the dead client restores the fast "not connected" guards.
        self.client = None;
        self.conn = None;
        self.monitor_conn = None;
        let mut containers = self.containers.lock().await;
        for (_, c) in containers.iter_mut() {
            c.clear_client();
        }
        Ok(())
    }

    async fn pause_vm_to_snapshot_inner(
        &mut self,
        destination_path: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
        keep_vm: bool,
        vm_paused: &mut bool,
    ) -> CResult<()> {
        if !keep_vm {
            self.quiesce_agent_for_pause().await;
        }

        let ch = self.ch.as_mut().unwrap().lock().await;

        let spec_dir = destination_path
            .strip_prefix("file://")
            .unwrap_or(destination_path);
        recreate_dir(spec_dir, "mkdir pause snapshot spec dir failed")?;

        let mut snapshot_dir = PathBuf::from(spec_dir);
        snapshot_dir.push("snapshot");
        stdfs::create_dir_all(&snapshot_dir).map_err(|e| {
            format!(
                "mkdir pause snapshot dir failed:{}:{}",
                snapshot_dir.display(),
                e
            )
        })?;

        let destination_url = format!("file://{}", snapshot_dir.display());
        if keep_vm {
            // Use the existing atomic VMM APIs directly instead of a keep_vm
            // mode on pause2snapshot: pause, then write the inline snapshot.
            // Both calls run under the hypervisor lock, so no other shim VMM
            // request can interleave between them, and the VM stays paused and
            // alive after success for Cubelet to destroy or resume. On any
            // failure the caller resumes the paused VM and reports a rollback.
            ch.pause_vm().await?;
            *vm_paused = true;
            ch.snapshot_vm_with_memory(&destination_url, memory_vol_url, snapshot_type, true)
                .await?;
        } else {
            ch.pause_vm_cube_with_config(&destination_url, memory_vol_url, snapshot_type)
                .await?;
            // vmshutdown event after pause2snapshot deletes the MicroVM
            let _ = ch
                .wait_notify(Duration::from_nanos(self.ctx.timeout_nano as u64))
                .await?;
        }
        drop(ch);

        // metadata.json is required by restore_vm (SnapshotInfo::load / eq).
        // Guest container id (often tpl-*_0) must be preserved so Resume create
        // matches the restored agent process table.
        self.store_pause_snapshot_metadata(spec_dir).await?;

        Ok(())
    }

    /// True when a PauseToSnapshot(keep_vm=true) left the VM paused and alive
    /// and neither resumed nor destroyed it yet.
    pub async fn pause_keep_vm_active(&self) -> bool {
        self.pause_keep_vm.lock().await.is_some() && self.paused().await
    }

    /// Auto-resume a keep-vm paused VM if Cubelet disappeared before either
    /// destroying or resuming it (bounded lease, no renewal needed).
    fn arm_pause_keep_vm_recovery(&self, ch: Arc<Mutex<CH::CubeHypervisor>>) {
        let lease = self.pause_keep_vm.clone();
        let state = self.state.clone();
        let log = self.log.clone();
        tokio::spawn(async move {
            let mut failures: u32 = 0;
            loop {
                sleep(SNAPSHOT_RECOVERY_INTERVAL).await;
                let expired = {
                    let guard = lease.lock().await;
                    match *guard {
                        Some(deadline) if Instant::now() >= deadline => true,
                        Some(_) => false,
                        None => return,
                    }
                };
                if !expired {
                    failures = 0;
                    continue;
                }
                let result = match ch.try_lock() {
                    Ok(hypervisor) => hypervisor.resume_vm().await,
                    Err(_) => continue,
                };
                match result {
                    Ok(()) => {
                        let resumed = {
                            let mut guard = lease.lock().await;
                            match *guard {
                                Some(deadline) if Instant::now() >= deadline => {
                                    *guard = None;
                                    true
                                }
                                _ => false,
                            }
                        };
                        if resumed {
                            let mut st = state.lock().await;
                            if *st == SandBoxState::Paused {
                                *st = SandBoxState::Normal;
                            }
                            warnf!(log, "keep-vm pause lease expired; resumed paused VM");
                        }
                        return;
                    }
                    Err(error) => {
                        failures += 1;
                        if failures < SNAPSHOT_RECOVERY_ATTEMPTS {
                            warnf!(
                                log,
                                "keep-vm pause auto-resume failed ({}/{}): {}",
                                failures,
                                SNAPSHOT_RECOVERY_ATTEMPTS,
                                error
                            );
                            continue;
                        }
                        let guard = lease.lock().await;
                        let still_expired = matches!(
                            *guard,
                            Some(deadline) if Instant::now() >= deadline
                        );
                        if still_expired {
                            drop(guard);
                            errf!(
                                log,
                                "keep-vm pause auto-resume failed after {} attempts; destroying paused VM: {}",
                                SNAPSHOT_RECOVERY_ATTEMPTS,
                                error
                            );
                            // Release the hypervisor guard before touching the
                            // lease lock.
                            let destroyed = ch.lock().await.delete_vm().await;
                            match destroyed {
                                Ok(()) => {
                                    *lease.lock().await = None;
                                    warnf!(
                                        log,
                                        "keep-vm paused VM destroyed after auto-resume failure"
                                    );
                                }
                                Err(destroy_error) => {
                                    // Keep the expired lease so Task.Delete (or
                                    // a retry of PauseSnapshotResume) still sees
                                    // an active keep-vm pause and retries the
                                    // VM destroy instead of exiting the shim
                                    // with the paused VMM still alive.
                                    errf!(
                                        log,
                                        "keep-vm paused VM destroy failed ({}); keeping lease for Task.Delete retry",
                                        destroy_error
                                    );
                                }
                            }
                        }
                        return;
                    }
                }
            }
        });
    }

    /// Resume the VM kept alive by PauseToSnapshot(keep_vm=true). The sandbox
    /// returns to Normal so it can keep serving after a pause rollback.
    /// Idempotent: a retry after a successful resume sees Normal and returns
    /// Ok(false). Returns Ok(true) only when this call resumed a paused VM, so
    /// callers can tell a real rollback from a PauseToSnapshot that failed
    /// before the guest was ever frozen.
    pub async fn resume_pause_snapshot_keep_vm(&mut self) -> CResult<bool> {
        let lease_active = self.pause_keep_vm.lock().await.is_some();
        if !lease_active {
            if *self.state.lock().await == SandBoxState::Normal {
                return Ok(false);
            }
            return Err("no keep-vm pause snapshot is active".into());
        }
        if *self.state.lock().await == SandBoxState::Normal {
            *self.pause_keep_vm.lock().await = None;
            return Ok(false);
        }
        if *self.state.lock().await != SandBoxState::Paused {
            return Err("sandbox is not paused for a keep-vm pause snapshot".into());
        }
        let ch = self.ch.as_ref().ok_or("hypervisor is unavailable")?.clone();
        ch.lock().await.resume_vm().await?;
        *self.pause_keep_vm.lock().await = None;
        *self.state.lock().await = SandBoxState::Normal;
        Ok(true)
    }

    /// Destroy the paused VM kept alive by PauseToSnapshot(keep_vm=true) when
    /// Cubelet commits the pause and reaps the shim through Task.Delete.
    pub async fn destroy_keep_vm_paused_vm(&mut self) -> CResult<()> {
        if self.pause_keep_vm.lock().await.is_none() {
            return Ok(());
        }
        let ch = self.ch.as_ref().ok_or("hypervisor is unavailable")?.clone();
        let result = ch.lock().await.delete_vm().await;
        if result.is_ok() {
            *self.pause_keep_vm.lock().await = None;
        }
        result
    }

    async fn apply_post_restore_resize(&mut self) -> CResult<()> {
        let snap_cpu = self.conf.vm_res.effective_snap_cpu();
        let snap_mem = self.conf.vm_res.effective_snap_memory();
        let desired_vcpus = if self.conf.vm_res.cpu > snap_cpu {
            Some(u8::try_from(self.conf.vm_res.cpu).map_err(|_| {
                format!(
                    "desired vcpus {} exceeds max supported u8::MAX",
                    self.conf.vm_res.cpu
                )
            })?)
        } else {
            None
        };
        let desired_ram =
            (self.conf.vm_res.memory > snap_mem).then_some(self.conf.vm_res.memory * 1024 * 1024);

        infof!(
            self.log,
            "post-restore resize vm: cpu {}->{}, mem {}->{} MiB",
            snap_cpu,
            self.conf.vm_res.cpu,
            snap_mem,
            self.conf.vm_res.memory
        );

        {
            let ch = self
                .ch
                .as_ref()
                .ok_or_else(|| "hypervisor is None in apply_post_restore_resize".to_string())?
                .lock()
                .await;
            ch.resize_vm(desired_vcpus, desired_ram).await?;
        }

        let client = self
            .client
            .as_ref()
            .ok_or_else(|| "client is None in apply_post_restore_resize".to_string())?
            .lock()
            .await;
        let mut ctx = self.ctx.clone();
        ctx.timeout_nano = 25 * 1000 * 1000 * 1000;
        let added_cpus = self.conf.vm_res.cpu.saturating_sub(snap_cpu);
        let req = agent::OnlineCPUMemRequest {
            wait: true,
            nb_cpus: added_cpus,
            cpu_only: desired_ram.is_none(),
            target_cpus: if added_cpus > 0 {
                self.conf.vm_res.cpu
            } else {
                0
            },
            target_memory_mb: if desired_ram.is_some() {
                self.conf.vm_res.memory
            } else {
                0
            },
            ..Default::default()
        };
        client
            .online_cpu_mem(ctx, &req)
            .await
            .map_err(|e| format!("online cpu/mem after resize failed:{}", e))?;
        drop(client);

        self.conf.vm_res.snap_cpu = self.conf.vm_res.cpu;
        self.conf.vm_res.snap_memory = self.conf.vm_res.memory;
        Ok(())
    }

    fn collect_pending_rootfs_resizes(
        &self,
        resized_indices: &[usize],
    ) -> CResult<Vec<PendingRootfsResize>> {
        let mut pending = Vec::new();
        for &i in resized_indices {
            let Some(d) = self.conf.disk.get(i) else {
                continue;
            };
            let actual = host_disk_size_bytes(&d.path)?;
            // Align down to 512-byte virtio-blk sector boundary to match hypervisor Block::new.
            let expected = actual & !511u64;
            pending.push(PendingRootfsResize {
                guest_mount_point: Disk::guest_mount_point(i as u32),
                host_path: d.path.clone(),
                expected_device_size_bytes: expected,
            });
        }
        Ok(pending)
    }

    /// On cold boot (e.g. evacuation rootfs-only rebuild), collect only disks
    /// explicitly marked `need_resize` by Cubelet instead of scanning disk 0 blindly.
    fn collect_cold_boot_rootfs_resizes(&self) -> CResult<Vec<PendingRootfsResize>> {
        let mut pending = Vec::new();
        for (i, d) in self.conf.disk.iter().enumerate() {
            if !d.need_resize {
                continue;
            }
            if d.fs_type != "ext4" {
                return Err(format!(
                    "online rootfs resize is only supported on ext4 disks, got {} for {}",
                    d.fs_type, d.path
                ));
            }
            let actual = host_disk_size_bytes(&d.path)? & !511u64;
            pending.push(PendingRootfsResize {
                guest_mount_point: Disk::guest_mount_point(i as u32),
                host_path: d.path.clone(),
                expected_device_size_bytes: actual,
            });
        }
        Ok(pending)
    }

    async fn apply_post_restore_rootfs_resize(&mut self) -> CResult<()> {
        let pending = std::mem::take(&mut self.pending_rootfs_resizes);
        let client = self
            .client
            .as_ref()
            .ok_or_else(|| "client is None in apply_post_restore_rootfs_resize".to_string())?
            .lock()
            .await
            .clone();

        let details_req = agent::GuestDetailsRequest::default();
        let mut probe_ctx = self.ctx.clone();
        probe_ctx.timeout_nano = 15 * 1000 * 1000 * 1000;
        let details = client
            .get_guest_details(probe_ctx, &details_req)
            .await
            .map_err(|e| format!("probe guest rootfs resize capability failed: {e}"))?;
        if !details.support_rootfs_resize {
            return Err(
                "guest agent does not support online rootfs resize (upgrade cube-agent)".into(),
            );
        }

        for item in pending {
            infof!(
                self.log,
                "post-restore online rootfs resize: mount={}, host={}, expected_bytes={}",
                item.guest_mount_point,
                item.host_path,
                item.expected_device_size_bytes
            );
            let mut ctx = self.ctx.clone();
            // Sit above cube-agent's internal 60s FSRESIZE_TIMEOUT so agent-side
            // timeout/error diagnostics surface before the ttrpc client gives up.
            ctx.timeout_nano = 70 * 1000 * 1000 * 1000;
            let req = agent::ResizeRootfsRequest {
                mount_point: item.guest_mount_point.clone(),
                expected_device_size_bytes: item.expected_device_size_bytes,
                ..Default::default()
            };
            let resp = client.resize_rootfs(ctx, &req).await.map_err(|e| {
                format!(
                    "online rootfs resize failed on {}: {e}",
                    item.guest_mount_point
                )
            })?;
            infof!(
                self.log,
                "post-restore online rootfs resize done: mount={}, device_bytes={}, fs_bytes={}, blocks={}*{}",
                item.guest_mount_point,
                resp.device_size_bytes,
                resp.filesystem_size_bytes,
                resp.block_count,
                resp.block_size_bytes
            );
        }
        Ok(())
    }

    async fn store_pause_snapshot_metadata(&self, spec_dir: &str) -> CResult<()> {
        let mut snap_info = SnapshotInfo::new_with_limits(
            self.conf.vm_res.cpu,
            self.conf.vm_res.effective_max_cpu(),
            self.conf.vm_res.effective_snap_memory(),
            self.conf.vm_res.effective_max_memory(),
        );
        snap_info.set_image_version_for_path(self.conf.os_image_path.as_str())?;
        snap_info.set_agent_version(self.conf.agent_path.as_str())?;
        snap_info.set_kernel_version(self.conf.kernel.as_str())?;
        snap_info.set_disks(&self.conf.disk);
        snap_info.set_pmems(&self.conf.pmem);
        {
            let containers = self.containers.lock().await;
            if let Some(c) = containers.values().next() {
                let guest_id = c.get_id();
                if !guest_id.is_empty() {
                    snap_info.app_snapshot_container_id = Some(guest_id);
                }
            }
        }

        let mut metadata = PathBuf::from(spec_dir);
        metadata.push("metadata.json");
        snap_info.store(metadata.as_path())
    }

    pub async fn resume_vm(&mut self) -> CResult<()> {
        // Legacy pausevm resume removed; CoW pause resume is Master Create
        // from the pause snapshot (not Task::Resume).
        Err("legacy pausevm resume is removed".into())
    }

    /// Rollback: delete the current VM, then resume from a caller-supplied
    /// snapshot. Uses `VmDelete` instead of a temporary checkpoint snapshot,
    /// which avoids the I/O cost of writing VM memory to disk.
    ///
    /// Preflight failures before teardown are lossless. Once teardown starts,
    /// any failure destroys the VM and leaves the sandbox `Exited`.
    ///
    /// * `target_config` – `RestoreConfig` pointing to the desired snapshot.
    ///   `source_url` and `disks` are mandatory; `net`/`fs`/etc. override the
    ///   live host bindings when present.
    pub async fn rollback_vm(
        sb: OwnedMutexGuard<Self>,
        lifecycle: OwnedMutexGuard<()>,
        target_config: RestoreConfig,
        trace: &Trace,
        has_deadline: bool,
    ) -> CResult<()> {
        let mut guard = RollbackGuard::default();
        let prepared = trace
            .start(telemetry::SPAN_ROLLBACK_TEARDOWN)
            .run(async {
                if target_config.source_url.as_os_str().is_empty() {
                    return Err("rollback restore_config.source_url is empty".to_string());
                }
                if sb.fork_snapshot_active().await {
                    return Err("snapshot is in progress".to_string());
                }
                if !sb.normal().await {
                    return Err("sandbox not running, cannot rollback".to_string());
                }
                if sb.pause_vm_forbidding().await {
                    return Err(capabilities::coded_pause_busy());
                }
                let merged = sb.merge_rollback_restore_config(target_config)?;
                Self::validate_rollback_snapshot(&merged)?;

                // The monitor may have reported a shutdown during preflight.
                {
                    let mut state = sb.state.lock().await;
                    if *state != SandBoxState::Normal {
                        return Err("sandbox not running, cannot rollback".to_string());
                    }
                    *state = SandBoxState::RollingBack;
                }
                // Arm only after preflight. There is no await between the state
                // change and transferring both locks.
                let (sb, _) = guard.locks.insert((sb, lifecycle));
                // disconnect_agent aborts the OLD monitor_vm / watch_oom tasks
                // before we delete the VM out from under them.
                sb.disconnect_agent().await?;

                // Delete the current VM in place of a checkpoint snapshot.
                // VmDelete shuts the VM down and destroys its object; the VMM process
                // stays alive and can immediately host the restored VM.
                sb.delete_vm().await?;

                // VmDelete pushes a VmShutdown event into the hypervisor's event
                // queue. The fresh monitor_vm spawned by resume_vm_with_config
                // would otherwise consume that stale event on its first iteration
                // and treat the freshly-restored VM as crashed: aborted=true →
                // SandBoxState::Exited → notify_vm_shutdown to all containers,
                // poisoning the next pause/resume request with "sandbox not in
                // normal state". Drain everything left in the queue here.
                if let Some(ch_arc) = sb.ch.as_ref() {
                    let ch = ch_arc.lock().await;
                    while let Ok(ev) = ch.try_wait_notify() {
                        infof!(sb.log, "rollback: drained stale hypervisor event {:?}", ev);
                    }
                }
                Ok((sb, merged))
            })
            .await;

        let result = match prepared {
            Ok((sb, cfg)) => sb.resume_vm_with_config(cfg, trace, has_deadline).await,
            Err(e) => Err(e),
        };
        if result.is_ok() {
            guard.locks.take();
        } else if let Some(cleanup) = guard.start_cleanup() {
            // Wait on ordinary errors. Cancellation here cannot stop or repeat cleanup.
            cleanup
                .await
                .map_err(|e| format!("rollback cleanup failed: {e}"))?;
        }
        result
    }

    async fn delete_vm(&mut self) -> CResult<()> {
        let Some(ch) = self.ch.as_ref() else {
            return Ok(());
        };
        let ch = ch.lock().await;
        ch.delete_vm().await
    }

    async fn resume_vm_with_config(
        &mut self,
        restore_config: RestoreConfig,
        trace: &Trace,
        has_deadline: bool,
    ) -> CResult<()> {
        {
            let state = self.state.lock().await;
            if *state != SandBoxState::RollingBack {
                return Err("sandbox is not rolling back".to_string());
            }
        }
        let applied_disks: Vec<DiskConfig> = restore_config.disks.clone().unwrap_or_default();
        trace
            .start(telemetry::SPAN_RESTORE_VM)
            .run(async {
                let Some(ch) = self.ch.as_ref() else {
                    return Err("hypervisor is not initialized".to_string());
                };
                let ch = ch.lock().await;
                ch.resume_vm_cube_with_config(restore_config).await
            })
            .await?;
        self.conf.apply_restored_disks(&applied_disks);

        trace
            .start(telemetry::SPAN_ROLLBACK_RECONNECT)
            .run(async {
                self.connect_agent_with_retry(true, has_deadline).await?;
                let client = self.client.as_ref().ok_or("client is None")?;
                {
                    let mut containers = self.containers.lock().await;
                    for (_, c) in containers.iter_mut() {
                        c.set_client(client.clone()).await?;
                    }
                }
                let (sender, handle) = self.watch_oom().await?;
                self.tx_oom_exited = Some(sender);
                self.oom_handle = Some(Arc::new(handle));
                //monitor guest
                let (sender, handle) = self.monitor_vm(false).await?;
                self.tx_monitor_exited = Some(sender);
                self.monitor_handle = Some(Arc::new(handle));
                Ok::<(), String>(())
            })
            .await?;

        {
            let mut state = self.state.lock().await;
            *state = SandBoxState::Normal;
        }
        Ok(())
    }
}

/// Thaw with an explicit reconnect, for callers whose cached agent channel
/// may be stale (background recovery, resume).
async fn thaw_rootfs_with_reconnect(
    sandbox_id: &str,
    client: Option<&Arc<Mutex<agent_ttrpc::AgentServiceClient>>>,
    mount_point: &str,
) -> CResult<()> {
    if let Some(client) = client {
        let client = client.lock().await.clone();
        let req = agent::ThawRootfsRequest {
            mount_point: mount_point.to_string(),
            ..Default::default()
        };
        if tokio::time::timeout(
            FREEZE_CALL_BACKSTOP,
            client.thaw_rootfs(freeze_rpc_context(), &req),
        )
        .await
        .map(|r| r.is_ok())
        .unwrap_or(false)
        {
            return Ok(());
        }
    }
    let conn = AsyncUtils::connect_agent(&sandbox_id.to_string()).await?;
    let client = agent_ttrpc::AgentServiceClient::new(conn);
    let req = agent::ThawRootfsRequest {
        mount_point: mount_point.to_string(),
        ..Default::default()
    };
    tokio::time::timeout(
        FREEZE_CALL_BACKSTOP,
        client.thaw_rootfs(freeze_rpc_context(), &req),
    )
    .await
    .map_err(|_| format!("{ERR_THAW_FAILED}: thaw {mount_point} timed out after reconnect"))?
    .map(|_| ())
    .map_err(|e| {
        format!("{ERR_THAW_FAILED}: thaw {mount_point} failed after reconnect: {e}").into()
    })
}

fn recreate_dir(path: &str, context: &str) -> CResult<()> {
    let _ = std::fs::remove_dir_all(path);
    if let Err(e) = std::fs::create_dir_all(path) {
        return Err(format!("{}:{}", context, e).into());
    }
    Ok(())
}

/// Build the guest hostname from the sandbox ID.
///
/// Uses a 12-character prefix so the prompt matches `cubecli ls` truncated
/// CONTAINER/CUBEBOX IDs. Collisions are fine: each sandbox has its own UTS
/// namespace.
fn hostname_from_sandbox_id(id: &str) -> String {
    id.chars().take(12).collect()
}

fn normalize_dns_for_agent(entry: &str) -> CResult<String> {
    let trimmed = entry.trim();
    if trimmed.is_empty() {
        return Err("dns entry is empty".to_string());
    }

    if let Some(ip) = trimmed.strip_prefix("nameserver ") {
        let ip = ip.trim();
        ip.parse::<IpAddr>()
            .map_err(|_| format!("invalid dns ip {}", entry))?;
        return Ok(format!("nameserver {}", ip));
    }

    // Pass through resolv.conf search/options lines from followNodeDns.
    if let Some(rest) = trimmed.strip_prefix("search ") {
        let domains: Vec<&str> = rest.split_whitespace().collect();
        if domains.is_empty() {
            return Err(format!("invalid dns search entry {}", entry));
        }
        return Ok(format!("search {}", domains.join(" ")));
    }
    if let Some(rest) = trimmed.strip_prefix("options ") {
        let opts: Vec<&str> = rest.split_whitespace().collect();
        if opts.is_empty() {
            return Err(format!("invalid dns options entry {}", entry));
        }
        return Ok(format!("options {}", opts.join(" ")));
    }

    let ip = trimmed
        .parse::<IpAddr>()
        .map_err(|_| format!("invalid dns ip {}", entry))?;
    Ok(format!("nameserver {}", ip))
}

fn host_disk_size_bytes(path: &str) -> CResult<u64> {
    use std::io::{Seek, SeekFrom};

    // Use lseek(SEEK_END) instead of BLKGETSIZE64 ioctl: it works uniformly for
    // regular files and block devices (e.g. cubestor NVMe/NBD) and is permitted
    // by the in-process hypervisor seccomp filter.
    let mut file =
        stdfs::File::open(path).map_err(|e| format!("open host rootfs disk {path} failed: {e}"))?;
    file.seek(SeekFrom::End(0))
        .map_err(|e| format!("seek host rootfs disk {path} failed: {e}"))
}

#[cfg(test)]
mod tests {
    use crate::capabilities;
    use nix::sys::socket::{socketpair, AddressFamily, SockFlag, SockType};
    use oci_spec::runtime::SpecBuilder;
    use opentelemetry::trace::Status;
    use protobuf::MessageDyn;
    use std::collections::{HashMap, HashSet};
    use std::os::fd::IntoRawFd;
    use std::sync::Arc;
    use tokio::sync::mpsc::channel;
    use tokio::sync::Mutex;

    use crate::common::PRODUCT_CUBEBOX;
    use crate::container::container_mgr::ContainerInfo;
    use crate::container::{Container, ANNO_APP_SNAPSHOT_CONTAINER_ID};

    use super::agent;
    use super::agent_ttrpc;
    use super::config;
    use super::hostname_from_sandbox_id;
    use super::normalize_dns_for_agent;
    use super::Log;
    use super::RestoreConfig;
    use super::SandBox;
    use super::SandBoxState;
    use super::Trace;
    use super::{
        freeze_rpc_context, SnapshotFreezeState, SnapshotHold, SnapshotMode,
        ERR_FREEZE_UNSUPPORTED, ERR_ROOTFS_UNSUPPORTED, FREEZE_CALL_BACKSTOP, FREEZE_RPC_TIMEOUT,
    };
    use crate::hypervisor::config::HypConfig;
    use crate::hypervisor::cube_hypervisor::CubeHypervisor;
    use cube_hypervisor::SnapshotType;

    use std::path::PathBuf;

    use crate::sandbox::net::Interface;
    use cube_hypervisor::config::BackendFsConfig;
    use cube_hypervisor::vm_config::{DiskConfig, NetConfig};

    fn new_ut_sandbox() -> SandBox {
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        SandBox::new("ut".to_string(), Log::default(), false, tx)
    }

    #[tokio::test(start_paused = true)]
    async fn reconnect_without_rpc_deadline_times_out_after_ten_seconds() {
        let start = tokio::time::Instant::now();
        let slow = tokio::time::sleep(std::time::Duration::from_secs(11));
        assert!(super::wait_for_reconnect(false, slow).await.is_err());
        assert_eq!(start.elapsed(), std::time::Duration::from_secs(10));
    }

    #[tokio::test(start_paused = true)]
    async fn reconnect_with_rpc_deadline_can_outlast_the_fallback() {
        let slow = tokio::time::sleep(std::time::Duration::from_secs(61));
        super::wait_for_reconnect(true, slow).await.unwrap();
    }

    /// Drops the peer so every agent RPC on this client fails immediately.
    fn attach_dead_agent(sb: &mut SandBox) {
        let (client_fd, peer_fd) = socketpair(
            AddressFamily::Unix,
            SockType::Stream,
            None,
            SockFlag::empty(),
        )
        .unwrap();
        drop(peer_fd);
        let client = ttrpc::r#async::Client::new(client_fd.into_raw_fd());
        sb.client = Some(Arc::new(Mutex::new(agent_ttrpc::AgentServiceClient::new(
            client,
        ))));
    }

    #[tokio::test]
    async fn filesystem_only_capture_rejects_a_memory_volume() {
        let mut sb = new_ut_sandbox();
        let err = sb
            .capture_snapshot_frozen(
                "snap-1",
                "/tmp/spec",
                Some("dev://memory".to_string()),
                SnapshotType::Full,
                SnapshotMode::FsOnly,
                Some("/data/rootfs.img"),
            )
            .await
            .unwrap_err();
        assert!(err.to_string().contains("must not carry a memory volume"));
        assert!(!sb.snapshot_is_frozen().await);
    }

    #[tokio::test]
    async fn filesystem_only_capture_requires_a_rootfs_mount() {
        let mut sb = new_ut_sandbox();
        let err = sb
            .capture_snapshot_frozen(
                "snap-1",
                "/tmp/spec",
                None,
                SnapshotType::Full,
                SnapshotMode::FsOnly,
                None,
            )
            .await
            .unwrap_err();
        assert!(err.to_string().contains("rootfs host path is required"));
        assert!(!sb.snapshot_is_frozen().await);

        // A host path that is not a blk-cube disk cannot be mapped to a guest
        // mount either; refuse before touching the VM.
        let err = sb
            .capture_snapshot_frozen(
                "snap-1",
                "/tmp/spec",
                None,
                SnapshotType::Full,
                SnapshotMode::FsOnly,
                Some("/data/not-a-disk"),
            )
            .await
            .unwrap_err();
        assert!(err.to_string().contains(ERR_ROOTFS_UNSUPPORTED));
        assert!(!sb.snapshot_is_frozen().await);
    }

    #[tokio::test]
    async fn filesystem_only_capture_rejects_an_agent_without_freeze_support() {
        let mut sb = new_ut_sandbox();
        sb.conf
            .disk_path_map
            .insert("/data/rootfs.img".to_string(), 1);
        attach_dead_agent(&mut sb);

        let err = sb
            .capture_snapshot_frozen(
                "snap-1",
                "/tmp/spec",
                None,
                SnapshotType::Full,
                SnapshotMode::FsOnly,
                Some("/data/rootfs.img"),
            )
            .await
            .unwrap_err();
        assert!(err.to_string().contains(ERR_FREEZE_UNSUPPORTED));
        assert!(!sb.snapshot_is_frozen().await);
    }

    #[test]
    fn the_freeze_calls_use_their_own_timeout_budget() {
        assert_eq!(
            freeze_rpc_context().timeout_nano,
            FREEZE_RPC_TIMEOUT.as_nanos() as i64,
            "freeze/thaw must not inherit the sandbox-wide short context"
        );
        assert!(
            FREEZE_CALL_BACKSTOP > FREEZE_RPC_TIMEOUT,
            "the outer timer must never fire before the RPC budget"
        );
    }

    #[test]
    fn a_failed_hold_is_only_dropped_when_the_release_is_proven() {
        let mut state = SnapshotFreezeState::Frozen {
            id: "snap-1".to_string(),
            deadline: std::time::Instant::now(),
            hold: SnapshotHold::Rootfs {
                mount_point: "/run/blk-cube/vdb".to_string(),
            },
        };
        state.failed_hold(false);
        match &state {
            SnapshotFreezeState::Frozen { deadline, .. } => assert!(
                *deadline <= std::time::Instant::now(),
                "a failed capture must hand the disk to the recovery task immediately"
            ),
            _ => panic!("an unproven release must stay Frozen"),
        }
        state.failed_hold(true);
        assert!(matches!(state, SnapshotFreezeState::Idle));
    }

    #[tokio::test]
    async fn resume_keeps_the_hold_when_the_guest_cannot_be_reached() {
        let mut sb = new_ut_sandbox();
        attach_dead_agent(&mut sb);
        *sb.snapshot_frozen.lock().await = SnapshotFreezeState::Frozen {
            id: "snap-1".to_string(),
            deadline: std::time::Instant::now(),
            hold: SnapshotHold::Rootfs {
                mount_point: "/run/blk-cube/vdb".to_string(),
            },
        };

        assert!(sb.resume_snapshot_frozen("snap-1").await.is_err());
        assert!(sb.snapshot_is_frozen().await);
    }

    #[tokio::test]
    async fn resume_without_a_hold_is_a_noop() {
        let mut sb = new_ut_sandbox();
        sb.resume_snapshot_frozen("snap-1").await.unwrap();
        assert!(!sb.snapshot_is_frozen().await);
    }

    async fn rollback(
        sb: &Arc<Mutex<SandBox>>,
        cfg: RestoreConfig,
        trace: &Trace,
    ) -> crate::common::CResult<()> {
        let lifecycle = Arc::new(Mutex::new(())).lock_owned().await;
        SandBox::rollback_vm(sb.clone().lock_owned().await, lifecycle, cfg, trace, false).await
    }

    #[tokio::test]
    async fn rollback_teardown_stage_reports_under_the_caller_span() {
        let (exporter, _guard) = crate::telemetry::testutil::install();

        let sb = new_ut_sandbox();
        // A sandbox that is not Normal fails teardown's first check, before any
        // VMM call, so the stage outcome is observable without a live hypervisor.
        *sb.state.lock().await = SandBoxState::Paused;

        let trace = Trace::extract(
            &crate::telemetry::testutil::traced_call(crate::telemetry::testutil::INBOUND),
            crate::telemetry::testutil::SANDBOX_ID,
        );
        let cfg = RestoreConfig {
            source_url: std::path::PathBuf::from("/data/snap/1"),
            ..Default::default()
        };
        let sb = Arc::new(Mutex::new(sb));
        assert!(rollback(&sb, cfg, &trace).await.is_err());

        let spans = exporter.finished();
        assert_eq!(spans.len(), 1, "one teardown span: {spans:?}");
        let span = &spans[0];
        assert_eq!(span.name.as_ref(), crate::telemetry::SPAN_ROLLBACK_TEARDOWN);
        assert_eq!(span.status, Status::error("error"));
        assert_eq!(
            span.span_context.trace_id().to_string(),
            crate::telemetry::testutil::INBOUND_TRACE_ID
        );
        assert_eq!(
            span.parent_span_id.to_string(),
            crate::telemetry::testutil::INBOUND_PARENT_ID
        );
    }

    #[tokio::test]
    async fn rollback_teardown_stage_records_nothing_without_a_traceparent() {
        let (exporter, _guard) = crate::telemetry::testutil::install();

        let sb = new_ut_sandbox();
        *sb.state.lock().await = SandBoxState::Paused;

        let trace = Trace::extract(&HashMap::new(), crate::telemetry::testutil::SANDBOX_ID);
        let cfg = RestoreConfig {
            source_url: std::path::PathBuf::from("/data/snap/1"),
            ..Default::default()
        };
        let sb = Arc::new(Mutex::new(sb));
        assert!(rollback(&sb, cfg, &trace).await.is_err());
        assert!(
            exporter.finished().is_empty(),
            "an untraced rollback must record nothing"
        );
    }

    #[tokio::test]
    async fn rollback_teardown_stage_rejects_empty_source_url() {
        let (exporter, _guard) = crate::telemetry::testutil::install();

        let sb = new_ut_sandbox();
        // Normal state so the empty source_url is the check that fails, and it
        // must still be attributed to the teardown stage.
        *sb.state.lock().await = SandBoxState::Normal;

        let trace = Trace::extract(
            &crate::telemetry::testutil::traced_call(crate::telemetry::testutil::INBOUND),
            crate::telemetry::testutil::SANDBOX_ID,
        );
        let cfg = RestoreConfig::default();
        let sb = Arc::new(Mutex::new(sb));
        assert!(rollback(&sb, cfg, &trace).await.is_err());

        let spans = exporter.finished();
        assert_eq!(spans.len(), 1, "one teardown span: {spans:?}");
        assert_eq!(
            spans[0].name.as_ref(),
            crate::telemetry::SPAN_ROLLBACK_TEARDOWN
        );
        assert_eq!(spans[0].status, Status::error("error"));
    }

    #[test]
    fn rootfs_guest_mount_point_tracks_restored_disk_paths() {
        use cube_hypervisor::vm_config::DiskConfig;
        use std::path::PathBuf;

        let mut sb = new_ut_sandbox();
        sb.conf.disk = vec![
            super::Disk {
                path: "/dev/data-0".to_string(),
                ..Default::default()
            },
            super::Disk {
                path: "/dev/rootfs-gen1".to_string(),
                ..Default::default()
            },
        ];
        sb.conf.disk_path_map.insert("/dev/data-0".to_string(), 0);
        sb.conf
            .disk_path_map
            .insert("/dev/rootfs-gen1".to_string(), 1);

        assert_eq!(
            sb.rootfs_guest_mount_point(Some("/dev/rootfs-gen1"))
                .unwrap(),
            "/run/blk-cube/vdb"
        );

        sb.conf.apply_restored_disks(&[DiskConfig {
            id: Some("disk-1".to_string()),
            path: Some(PathBuf::from("/dev/rootfs-gen2")),
            ..Default::default()
        }]);

        assert_eq!(
            sb.rootfs_guest_mount_point(Some("/dev/rootfs-gen2"))
                .unwrap(),
            "/run/blk-cube/vdb"
        );
        let err = sb
            .rootfs_guest_mount_point(Some("/dev/rootfs-gen1"))
            .unwrap_err();
        assert!(err.to_string().contains(ERR_ROOTFS_UNSUPPORTED));
    }

    #[tokio::test]
    async fn failed_rollback_does_not_mutate_disk_path_map() {
        use cube_hypervisor::vm_config::DiskConfig;
        use std::path::PathBuf;

        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), Log::default(), false, tx);
        sb.conf.disk = vec![super::Disk {
            path: "/dev/rootfs-gen1".to_string(),
            ..Default::default()
        }];
        sb.conf
            .disk_path_map
            .insert("/dev/rootfs-gen1".to_string(), 0);
        *sb.state.lock().await = SandBoxState::Paused;

        let trace = Trace::extract(&HashMap::new(), crate::telemetry::testutil::SANDBOX_ID);
        let cfg = RestoreConfig {
            source_url: PathBuf::from("/data/snap/1"),
            disks: Some(vec![DiskConfig {
                id: Some("disk-0".to_string()),
                path: Some(PathBuf::from("/dev/rootfs-gen2")),
                ..Default::default()
            }]),
            ..Default::default()
        };
        let sb = Arc::new(Mutex::new(sb));
        assert!(rollback(&sb, cfg, &trace).await.is_err());

        let sb = sb.lock().await;
        assert_eq!(sb.conf.disk[0].path, "/dev/rootfs-gen1");
        assert_eq!(sb.conf.disk_path_map.get("/dev/rootfs-gen1"), Some(&0));
        assert_eq!(sb.conf.disk_path_map.get("/dev/rootfs-gen2"), None);
    }

    #[tokio::test]
    async fn expired_snapshot_freeze_rejects_resume_and_renew() {
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), Log::default(), false, tx);
        *sb.snapshot_frozen.lock().await = SnapshotFreezeState::Expired {
            id: "snap-1".to_string(),
        };

        assert!(!sb.snapshot_is_frozen().await);
        assert!(sb
            .renew_snapshot_frozen("snap-1")
            .await
            .unwrap_err()
            .to_string()
            .contains("lease expired"));
        assert!(sb
            .resume_snapshot_frozen("snap-1")
            .await
            .unwrap_err()
            .to_string()
            .contains("lease expired"));
        assert!(sb.resume_snapshot_frozen("snap-2").await.is_err());
    }

    #[tokio::test]
    async fn readiness_wait_failure_propagates_instead_of_reporting_ready() {
        let ch = CubeHypervisor::new(
            HypConfig {
                debug: false,
                log_level: log::LevelFilter::Info,
                sandbox_id: "ut".to_string(),
                ch_http_api: None,
            },
            Log::default(),
        );

        let err = SandBox::wait_vsock_ready(&ch, &Log::default())
            .await
            .unwrap_err();
        assert!(err.contains("uninitialized"), "{err}");
    }

    #[tokio::test]
    async fn test_sandbox_prepare_resource() {
        let log = Log::default();
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), log, false, tx);
        sb.conf.kernel = "ut_kernel".to_string();
        sb.conf.vm_res.cpu = 999;
        sb.conf.vm_res.memory = 999;
        sb.conf.product = PRODUCT_CUBEBOX.to_string();
        sb.conf.extra_kernel_params = vec![
            "custom.param=42".to_string(),
            "another.param=foo".to_string(),
        ];

        let vmconfig = sb.prepare_resource().await;
        assert!(vmconfig.is_ok());
        let vm_config = vmconfig.unwrap();

        assert_eq!(vm_config.vcpus, 999);
        assert_eq!(vm_config.memory_size, 999);
        assert_eq!(vm_config.kernel, "ut_kernel".to_string());
        assert!(vm_config.to_vm_config().balloon.is_some());
        assert!(vm_config.cmdlines.contains(&"custom.param=42".to_string()));
        assert!(vm_config
            .cmdlines
            .contains(&"another.param=foo".to_string()));

        let mut set_expect: HashSet<String> = vec![
            "highres=off",
            "clocksource=kvm-clock",
            "agent.unified_cgroup_hierarchy=true",
        ]
        .into_iter()
        .map(|s| s.to_string())
        .collect();
        let set_unexpect: HashSet<String> = vec!["clocksource=tsc", "tsc=reliable"]
            .into_iter()
            .map(|s| s.to_string())
            .collect();

        for cmd in vm_config.cmdlines.iter() {
            assert!(!set_unexpect.contains(cmd), "unexpect {} in cmdlines", cmd);
            if set_expect.contains(cmd) {
                set_expect.remove(cmd);
            }
        }
        assert!(
            set_expect.is_empty(),
            "missing expected cmdlines: {:?}",
            set_expect
        );
    }

    #[tokio::test]
    async fn test_prepare_resource_derives_damon_monitor_region() {
        let log = Log::default();
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), log, false, tx);
        sb.conf.kernel = "ut_kernel".to_string();
        sb.conf.vm_res.cpu = 2;
        sb.conf.vm_res.memory = 4096;
        sb.conf.product = PRODUCT_CUBEBOX.to_string();
        sb.conf.extra_kernel_params = vec!["damon_reclaim.enabled=Y".to_string()];

        let vm_config = sb.prepare_resource().await.unwrap();
        let (want_start, want_end) =
            crate::sandbox::kernel_cmdline::damon_monitor_region(4096u64 << 20).unwrap();
        #[cfg(target_arch = "x86_64")]
        assert_eq!((want_start, want_end), (4096, 5368709120));

        assert!(vm_config
            .cmdlines
            .contains(&"damon_reclaim.enabled=Y".to_string()));
        assert!(vm_config
            .cmdlines
            .contains(&format!("damon_reclaim.monitor_region_start={want_start}")));
        assert!(vm_config
            .cmdlines
            .contains(&format!("damon_reclaim.monitor_region_end={want_end}")));
    }

    #[tokio::test]
    async fn test_prepare_resource_preserves_explicit_damon_monitor_region() {
        let log = Log::default();
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), log, false, tx);
        sb.conf.kernel = "ut_kernel".to_string();
        sb.conf.vm_res.cpu = 2;
        sb.conf.vm_res.memory = 4096;
        sb.conf.product = PRODUCT_CUBEBOX.to_string();
        sb.conf.extra_kernel_params = vec![
            "damon_reclaim.enabled=Y".to_string(),
            "damon_reclaim.monitor_region_start=1048576".to_string(),
            "damon_reclaim.monitor_region_end=2097152".to_string(),
        ];

        let vm_config = sb.prepare_resource().await.unwrap();
        let start_entries: Vec<_> = vm_config
            .cmdlines
            .iter()
            .filter(|c| c.starts_with("damon_reclaim.monitor_region_start="))
            .collect();
        let end_entries: Vec<_> = vm_config
            .cmdlines
            .iter()
            .filter(|c| c.starts_with("damon_reclaim.monitor_region_end="))
            .collect();
        assert_eq!(
            start_entries,
            vec!["damon_reclaim.monitor_region_start=1048576"]
        );
        assert_eq!(
            end_entries,
            vec!["damon_reclaim.monitor_region_end=2097152"]
        );
    }

    #[tokio::test]
    async fn test_prepare_resource_rejects_partial_damon_monitor_region() {
        let log = Log::default();
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), log, false, tx);
        sb.conf.kernel = "ut_kernel".to_string();
        sb.conf.vm_res.cpu = 2;
        sb.conf.vm_res.memory = 4096;
        sb.conf.product = PRODUCT_CUBEBOX.to_string();
        sb.conf.extra_kernel_params = vec![
            "damon_reclaim.enabled=Y".to_string(),
            "damon_reclaim.monitor_region_start=4096".to_string(),
        ];

        let err = sb.prepare_resource().await.unwrap_err();
        assert!(err.contains("must be set together"), "{err}");
    }

    #[tokio::test]
    async fn test_prepare_resource_legacy_cgroup_mode_skips_unified_hierarchy() {
        let log = Log::default();
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let mut sb = SandBox::new("ut".to_string(), log, false, tx);
        let mut annos = HashMap::new();
        annos.insert("cube.master.cgroup_mode".to_string(), "legacy".to_string());
        sb.spec = SpecBuilder::default().annotations(annos).build().unwrap();
        let kernel = std::env::temp_dir().join("ut_cgroup_legacy_kernel_img");
        std::fs::write(&kernel, b"placeholder-non-elf-kernel-image").unwrap();
        sb.conf.kernel = kernel.to_string_lossy().to_string();
        sb.conf.vm_res.cpu = 999;
        sb.conf.vm_res.memory = 999;
        sb.conf.product = PRODUCT_CUBEBOX.to_string();

        let vmconfig = sb.prepare_resource().await;
        let _ = std::fs::remove_file(&kernel);
        assert!(vmconfig.is_ok());
        let vm_config = vmconfig.unwrap();
        assert!(
            !vm_config
                .cmdlines
                .contains(&"agent.unified_cgroup_hierarchy=true".to_string()),
            "legacy cgroup mode must not inject the unified hierarchy cmdline"
        );
    }

    #[test]
    fn test_normalize_dns_for_agent_accepts_raw_ip() {
        let got = normalize_dns_for_agent(" 119.29.29.29 ").unwrap();
        assert_eq!(got, "nameserver 119.29.29.29");
    }

    #[test]
    fn test_normalize_dns_for_agent_accepts_prefixed_entry() {
        let got = normalize_dns_for_agent(" nameserver 8.8.8.8 ").unwrap();
        assert_eq!(got, "nameserver 8.8.8.8");
    }

    #[tokio::test]
    async fn guest_container_id_uses_restored_container_identity() {
        let (client_fd, _peer_fd) = socketpair(
            AddressFamily::Unix,
            SockType::Stream,
            None,
            SockFlag::empty(),
        )
        .unwrap();
        let client = ttrpc::r#async::Client::new(client_fd.into_raw_fd());
        let agent_client = Arc::new(Mutex::new(agent_ttrpc::AgentServiceClient::new(client)));
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let spec = SpecBuilder::default()
            .annotations(HashMap::from([(
                ANNO_APP_SNAPSHOT_CONTAINER_ID.to_string(),
                "guest-container".to_string(),
            )]))
            .build()
            .unwrap();
        let container = Container::new(
            "sandbox".to_string(),
            "real-task".to_string(),
            spec,
            agent_client,
            Log::default(),
            config::Config::default(),
            ContainerInfo::default(),
            tx.clone(),
            false,
        )
        .unwrap();
        let sandbox = SandBox::new("sandbox".to_string(), Log::default(), false, tx);
        sandbox
            .containers
            .lock()
            .await
            .insert("real-task".to_string(), container);

        assert_eq!(
            sandbox.guest_container_id("real-task").await.unwrap(),
            "guest-container"
        );
    }

    #[test]
    fn test_hostname_from_sandbox_id_uses_short_prefix() {
        let sandbox_id = "711be366a1b2c3d4e5f60718293a4b5c";
        assert_eq!(hostname_from_sandbox_id(sandbox_id), "711be366a1b2");

        let template_id = "tpl-cd1c0123456789abcdef0123";
        assert_eq!(hostname_from_sandbox_id(template_id), "tpl-cd1c0123");

        assert_eq!(hostname_from_sandbox_id("abc"), "abc");
    }

    #[test]
    fn test_normalize_dns_for_agent_accepts_search_and_options() {
        let got =
            normalize_dns_for_agent(" search  default.svc.cluster.local   svc.cluster.local ")
                .unwrap();
        assert_eq!(got, "search default.svc.cluster.local svc.cluster.local");

        let got = normalize_dns_for_agent(" options  ndots:5  timeout:2 ").unwrap();
        assert_eq!(got, "options ndots:5 timeout:2");
    }

    fn sandbox_with_restore_annos(annos: HashMap<String, String>) -> SandBox {
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(8);
        let mut sb = SandBox::new("ut".to_string(), Log::default(), false, tx);
        sb.spec = SpecBuilder::default().annotations(annos).build().unwrap();
        sb.conf.app_snapshot_restore = true;
        sb.conf.virtiofs = vec![config::VirtioFs {
            id: "virtio_rw".to_string(),
            ..Default::default()
        }];
        sb
    }

    fn virtiofs_sources(storages: &[agent::Storage]) -> Vec<String> {
        storages
            .iter()
            .filter(|s| s.driver == "virtio-fs")
            .map(|s| s.source.clone())
            .collect()
    }

    #[test]
    fn guest_mount_restore_matches_pause_and_fromsnap() {
        let pause = sandbox_with_restore_annos(HashMap::from([(
            config::ANNO_PAUSE_SNAPSHOT_ID.to_string(),
            "snap-pause1".to_string(),
        )]));
        assert!(pause.pause_resume());
        assert!(pause.guest_mount_restore());

        let from_snap = sandbox_with_restore_annos(HashMap::from([(
            config::ANNO_RUNTIME_SNAPSHOT_ID.to_string(),
            "snap-runtime1".to_string(),
        )]));
        assert!(!from_snap.pause_resume());
        assert!(from_snap.from_snapshot());
        assert!(from_snap.guest_mount_restore());

        let from_tpl = sandbox_with_restore_annos(HashMap::new());
        assert!(!from_tpl.pause_resume());
        assert!(!from_tpl.from_snapshot());
        assert!(!from_tpl.guest_mount_restore());
    }

    #[test]
    fn get_storages_skips_virtiofs_on_memory_restore() {
        let mut pause = sandbox_with_restore_annos(HashMap::from([(
            config::ANNO_PAUSE_SNAPSHOT_ID.to_string(),
            "snap-pause1".to_string(),
        )]));
        assert!(
            !virtiofs_sources(&pause.get_storages().unwrap()).contains(&"virtio_rw".to_string())
        );

        let mut from_snap = sandbox_with_restore_annos(HashMap::from([(
            config::ANNO_RUNTIME_SNAPSHOT_ID.to_string(),
            "snap-runtime1".to_string(),
        )]));
        assert!(!virtiofs_sources(&from_snap.get_storages().unwrap())
            .contains(&"virtio_rw".to_string()));

        let mut from_tpl = sandbox_with_restore_annos(HashMap::new());
        assert!(
            virtiofs_sources(&from_tpl.get_storages().unwrap()).contains(&"virtio_rw".to_string())
        );
    }

    #[tokio::test]
    async fn hotplug_virtiofs_rejects_invalid_requests() {
        let sb = Arc::new(Mutex::new(new_ut_sandbox()));
        let base = protoc::shim_ext::HotplugVirtioFsRequest {
            tag: "vol1".to_string(),
            shared_dir: "/data/vol1".to_string(),
            mount_path: "/data".to_string(),
            ..Default::default()
        };

        let mut req = base.clone();
        req.tag = "a/b".to_string();
        let err = SandBox::hotplug_virtiofs(&sb, &req).await.unwrap_err();
        assert!(
            err.starts_with(capabilities::ERR_HOTPLUG_INVALID_ARGUMENT),
            "{err}"
        );
        assert!(err.contains("tag"));

        let mut req = base.clone();
        req.shared_dir = String::new();
        assert!(SandBox::hotplug_virtiofs(&sb, &req)
            .await
            .unwrap_err()
            .contains("shared_dir"));

        let mut req = base.clone();
        req.mount_path = "relative".to_string();
        assert!(SandBox::hotplug_virtiofs(&sb, &req)
            .await
            .unwrap_err()
            .contains("mount_path"));

        for tag in ["..", ".", "vol\0", "vol 1"] {
            let mut req = base.clone();
            req.tag = tag.to_string();
            assert!(
                SandBox::hotplug_virtiofs(&sb, &req)
                    .await
                    .unwrap_err()
                    .contains("tag"),
                "{}",
                tag
            );
        }
        for path in ["/", "/..", "/data/../.."] {
            let mut req = base.clone();
            req.mount_path = path.to_string();
            assert!(
                SandBox::hotplug_virtiofs(&sb, &req)
                    .await
                    .unwrap_err()
                    .contains("mount_path"),
                "{}",
                path
            );
        }
    }

    #[tokio::test]
    async fn hotplug_virtiofs_checks_frozen_and_existing_share_rules() {
        let mut sb = new_ut_sandbox();
        sb.inited = true;
        sb.conf.virtiofs.push(config::VirtioFs {
            id: "ro_tag".to_string(),
            pci_bdf: "0000:00:07.0".to_string(),
            backendfs_config: Some(super::BackendFsConfig {
                shared_dir: "/host/ro".to_string(),
                read_only: true,
                ..Default::default()
            }),
            mounts: Vec::new(),
            ..Default::default()
        });

        // Re-using the same read-only tag with read_only=true reuses its PCI BDF.
        assert_eq!(
            sb.check_hotplug_virtiofs_ready("ro_tag", "/host/ro", true)
                .await
                .unwrap(),
            Some("0000:00:07.0".to_string())
        );

        // Requesting read-write mount on a read-only host share is rejected.
        let err = sb
            .check_hotplug_virtiofs_ready("ro_tag", "/host/ro", false)
            .await
            .unwrap_err();
        assert!(err.starts_with(capabilities::ERR_HOTPLUG_CONFLICT), "{err}");
        assert!(err.contains("read-only"));

        // Re-sharing an existing tag with a different host directory is rejected.
        assert!(sb
            .check_hotplug_virtiofs_ready("ro_tag", "/host/other", true)
            .await
            .unwrap_err()
            .contains("already shares"));

        // Snapshot-frozen sandboxes reject hotplug immediately.
        *sb.snapshot_frozen.lock().await = SnapshotFreezeState::Frozen {
            id: "snap-1".to_string(),
            deadline: super::Instant::now() + super::Duration::from_secs(30),
            hold: SnapshotHold::Rootfs {
                mount_point: "/".to_string(),
            },
        };
        assert!(sb
            .check_hotplug_virtiofs_ready("new_tag", "/host/new", false)
            .await
            .unwrap_err()
            .contains("frozen for snapshot"));
    }

    #[test]
    fn hotplug_backend_config_links_xattr_and_killpriv_v2() {
        let req = protoc::shim_ext::HotplugVirtioFsRequest {
            shared_dir: "/host/vol".to_string(),
            read_only: true,
            cache: "none".to_string(),
            writeback: true,
            no_readdirplus: true,
            ..Default::default()
        };
        let cfg = SandBox::hotplug_backend_config(&req).unwrap();
        assert_eq!(cfg.shared_dir, "/host/vol");
        assert!(cfg.read_only);
        assert_eq!(cfg.cache, 3);
        assert!(!cfg.writeback);
        assert!(cfg.no_readdirplus);
        assert!(!cfg.xattr);
        assert!(!cfg.killpriv_v2);
        assert_eq!(cfg.thread_pool_size, 0);

        let req_xattr = protoc::shim_ext::HotplugVirtioFsRequest {
            shared_dir: "/host/vol".to_string(),
            xattr: true,
            thread_pool_size: 4,
            writeback: true,
            ..Default::default()
        };
        let cfg_xattr = SandBox::hotplug_backend_config(&req_xattr).unwrap();
        assert_eq!(cfg_xattr.cache, 0);
        assert!(cfg_xattr.writeback);
        assert!(!cfg_xattr.no_readdirplus);
        assert!(cfg_xattr.xattr);
        assert!(cfg_xattr.killpriv_v2);
        assert_eq!(cfg_xattr.thread_pool_size, 4);

        let req_never = protoc::shim_ext::HotplugVirtioFsRequest {
            shared_dir: "/host/vol".to_string(),
            cache: "never".to_string(),
            ..Default::default()
        };
        assert!(SandBox::hotplug_backend_config(&req_never).is_err());

        let req_invalid = protoc::shim_ext::HotplugVirtioFsRequest {
            shared_dir: "/host/vol".to_string(),
            cache: "bogus".to_string(),
            ..Default::default()
        };
        assert!(SandBox::hotplug_backend_config(&req_invalid).is_err());
    }

    #[test]
    fn collect_cold_boot_rootfs_resizes_uses_explicit_need_resize_flag() {
        let dir = std::env::temp_dir().join(format!("shim-ext4-resize-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let img0 = dir.join("disk0.img");
        let img1 = dir.join("disk1.img");

        let f0 = std::fs::File::create(&img0).unwrap();
        f0.set_len(4 * 1024 * 1024).unwrap();
        let f1 = std::fs::File::create(&img1).unwrap();
        f1.set_len(8 * 1024 * 1024).unwrap();

        let mut sb = new_ut_sandbox();
        sb.conf.disk.push(super::Disk {
            path: img0.to_str().unwrap().to_string(),
            fs_type: "ext4".to_string(),
            size: 4 * 1024 * 1024,
            need_resize: false,
            ..Default::default()
        });
        sb.conf.disk.push(super::Disk {
            path: img1.to_str().unwrap().to_string(),
            fs_type: "ext4".to_string(),
            size: 8 * 1024 * 1024,
            need_resize: false,
            ..Default::default()
        });

        // Without explicit need_resize, cold boot never triggers resize blindly.
        assert!(sb.collect_cold_boot_rootfs_resizes().unwrap().is_empty());

        // Explicit need_resize on disk 1 targets /run/blk-cube/vdb without guessing disk 0.
        sb.conf.disk[1].need_resize = true;
        let pending = sb.collect_cold_boot_rootfs_resizes().unwrap();
        assert_eq!(pending.len(), 1);
        assert_eq!(pending[0].guest_mount_point, "/run/blk-cube/vdb");
        assert_eq!(pending[0].expected_device_size_bytes, 8 * 1024 * 1024);

        // Non-ext4 disk marked need_resize fails explicitly.
        sb.conf.disk[1].fs_type = "xfs".to_string();
        assert!(sb
            .collect_cold_boot_rootfs_resizes()
            .unwrap_err()
            .contains("only supported on ext4"));

        let _ = std::fs::remove_dir_all(&dir);
    }

    fn rollback_disk(id: &str, path: &str) -> DiskConfig {
        DiskConfig {
            id: Some(id.into()),
            path: Some(path.into()),
            ..Default::default()
        }
    }

    fn host_device_sandbox() -> SandBox {
        let mut sb = new_ut_sandbox();
        sb.conf.net.interfaces.push(Interface {
            name: Some("tap-b".into()),
            mac: "aa:bb:cc:dd:ee:ff".into(),
            ..Default::default()
        });
        sb.conf.disk.push(super::Disk {
            path: "/dev/gen0-root".into(),
            fs_type: "ext4".into(),
            size: 1024,
            fs_quota: 512,
            need_resize: true,
            ..Default::default()
        });
        sb.conf.disk_path_map.insert("/dev/gen0-root".into(), 0);
        sb.conf.fs = Some(config::Fs {
            backendfs_config: Some(BackendFsConfig::default()),
            ..Default::default()
        });
        sb.conf.virtiofs.push(config::VirtioFs {
            id: "vol-1".into(),
            backendfs_config: Some(BackendFsConfig {
                shared_dir: "/data/vol".into(),
                ..Default::default()
            }),
            ..Default::default()
        });
        sb.conf.pmem.push(super::Pmem {
            file: "/data/business-pmem".into(),
            fs_type: "ext4".into(),
            id: "pmem-0".into(),
            ..Default::default()
        });
        sb
    }

    fn snapshot_dir_for_test(config: Option<&str>, state: Option<&str>) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("shim-rb-snap-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&dir).unwrap();
        for (name, body) in [("config.json", config), ("state.json", state)] {
            if let Some(body) = body {
                std::fs::write(dir.join(name), body).unwrap();
            }
        }
        dir
    }

    fn rollback_config_for_dir(dir: &PathBuf, disks: Vec<DiskConfig>) -> RestoreConfig {
        RestoreConfig {
            source_url: PathBuf::from(format!("file://{}", dir.display())),
            disks: Some(disks),
            ..Default::default()
        }
    }

    #[test]
    fn rollback_merge_uses_live_host_bindings_and_allows_override() {
        let sb = host_device_sandbox();
        let caller = |disks: Option<Vec<DiskConfig>>| RestoreConfig {
            source_url: "file:///snap".into(),
            memory_vol_url: Some("/dev/mem".into()),
            disks,
            ..Default::default()
        };
        let merged = sb
            .merge_rollback_restore_config(caller(Some(vec![rollback_disk("disk-0", "/dev/gen1")])))
            .unwrap();
        assert_eq!(
            merged.net.as_ref().unwrap()[0].tap.as_deref(),
            Some("tap-b")
        );
        assert_eq!(merged.fs.as_ref().unwrap().len(), 2);
        assert_eq!(merged.pmem.as_ref().unwrap().len(), 3);
        assert!(merged.vsock.is_some());
        assert_eq!(
            merged.disks.unwrap()[0].path,
            Some(PathBuf::from("/dev/gen1"))
        );

        let explicit = RestoreConfig {
            source_url: "file:///snap".into(),
            disks: Some(vec![rollback_disk("disk-0", "/dev/gen1")]),
            net: Some(vec![NetConfig {
                tap: Some("tap-explicit".into()),
                ..Default::default()
            }]),
            fs: Some(vec![]),
            prefault: true,
            ..Default::default()
        };
        let merged = sb.merge_rollback_restore_config(explicit).unwrap();
        assert_eq!(merged.net.unwrap()[0].tap.as_deref(), Some("tap-explicit"));
        assert!(merged.fs.unwrap().is_empty());
        assert!(merged.prefault);

        for bad in [None, Some(vec![])] {
            assert!(sb
                .merge_rollback_restore_config(caller(bad))
                .unwrap_err()
                .contains("disks is required"));
        }
        let mut no_id = rollback_disk("disk-0", "/dev/gen1");
        no_id.id = None;
        let mut no_path = rollback_disk("disk-0", "/dev/gen1");
        no_path.path = Some(PathBuf::new());
        for bad in [no_id, no_path] {
            assert!(sb
                .merge_rollback_restore_config(caller(Some(vec![bad])))
                .unwrap_err()
                .contains("non-empty id and path"));
        }
        for bad_id in ["rootfs", "disk-99"] {
            assert!(sb
                .merge_rollback_restore_config(caller(Some(vec![rollback_disk(
                    bad_id,
                    "/dev/gen1"
                )])))
                .unwrap_err()
                .contains("disks id must be disk-"));
        }
    }

    #[tokio::test]
    async fn rollback_preflight_missing_snapshot_file_keeps_sandbox_normal() {
        let sb = Arc::new(Mutex::new(host_device_sandbox()));
        let trace = Trace::extract(&HashMap::new(), crate::telemetry::testutil::SANDBOX_ID);
        for (config, state) in [(None, Some("{}")), (Some("{}"), None)] {
            let dir = snapshot_dir_for_test(config, state);
            let cfg = rollback_config_for_dir(&dir, vec![rollback_disk("disk-0", "/dev/gen1")]);
            let err = rollback(&sb, cfg, &trace).await.unwrap_err();
            assert!(err.contains("rollback snapshot file is missing"), "{err}");
            assert!(sb.lock().await.normal().await);
            assert!(sb.lock().await.exit_info().await.is_none());
            let _ = std::fs::remove_dir_all(dir);
        }
        let dir = snapshot_dir_for_test(Some(r#"{"disks":[{"id":"disk-1"}]}"#), Some("{}"));
        let cfg = rollback_config_for_dir(&dir, vec![rollback_disk("disk-0", "/dev/gen1")]);
        let err = rollback(&sb, cfg, &trace).await.unwrap_err();
        assert!(err.contains("not present in snapshot config"), "{err}");
        std::fs::write(dir.join("config.json"), "not-json").unwrap();
        let cfg = rollback_config_for_dir(&dir, vec![rollback_disk("disk-0", "/dev/gen1")]);
        let err = rollback(&sb, cfg, &trace).await.unwrap_err();
        assert!(err.contains("parse rollback snapshot config"), "{err}");
        assert!(sb.lock().await.normal().await);
        let _ = std::fs::remove_dir_all(dir);
    }

    #[tokio::test(start_paused = true)]
    async fn cancelled_rollback_keeps_both_locks_until_teardown_finishes() {
        let dir = snapshot_dir_for_test(Some(r#"{"disks":[{"id":"disk-0"}]}"#), Some("{}"));
        let trace = Trace::extract(&HashMap::new(), crate::telemetry::testutil::SANDBOX_ID);
        for cancel_during_cleanup in [false, true] {
            let sb = host_device_sandbox();
            let state = sb.state.clone();
            // Stall cleanup at exit_info. Either cancel before VmDelete or
            // let the unlaunched VMM reject restore and start cleanup first.
            let pending_exit = sb.exit_info.clone().lock_owned().await;
            let pending_disconnect =
                (!cancel_during_cleanup).then(|| sb.trace_puller.clone().try_lock_owned().unwrap());
            let sb = Arc::new(Mutex::new(sb));
            let lifecycle = Arc::new(Mutex::new(()));
            let lifecycle_guard = lifecycle.clone().lock_owned().await;
            let mut rollback = Box::pin(SandBox::rollback_vm(
                sb.clone().lock_owned().await,
                lifecycle_guard,
                rollback_config_for_dir(&dir, vec![rollback_disk("disk-0", "/dev/gen1")]),
                &trace,
                true,
            ));
            assert!(futures::poll!(&mut rollback).is_pending());
            assert_eq!(*state.lock().await, SandBoxState::RollingBack);
            drop(rollback);
            tokio::task::yield_now().await;
            assert!(lifecycle.try_lock().is_err());
            assert!(sb.try_lock().is_err());
            drop(pending_disconnect);
            drop(pending_exit);
            tokio::time::timeout(std::time::Duration::from_secs(1), async {
                let _lifecycle = lifecycle.lock().await;
                let sb = sb.lock().await;
                assert_eq!(*state.lock().await, SandBoxState::Exited);
                assert_eq!(sb.exit_info().await.unwrap().0, 255);
            })
            .await
            .expect("rollback cleanup did not release the locks");
        }
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[tokio::test]
    async fn rollback_restore_failure_converges_to_exited() {
        let dir = snapshot_dir_for_test(Some(r#"{"disks":[{"id":"disk-0"}]}"#), Some("{}"));
        let sb = Arc::new(Mutex::new(host_device_sandbox()));
        let trace = Trace::extract(&HashMap::new(), crate::telemetry::testutil::SANDBOX_ID);
        let cfg = rollback_config_for_dir(&dir, vec![rollback_disk("disk-0", "/dev/gen1")]);
        let err = rollback(&sb, cfg, &trace).await.unwrap_err();
        assert!(err.contains("resume vm from snapshot failed"), "{err}");
        let sb = sb.lock().await;
        assert_eq!(*sb.state.lock().await, SandBoxState::Exited);
        assert_eq!(sb.exit_info().await.map(|(code, _)| code), Some(255));
        let _ = std::fs::remove_dir_all(dir);
    }

    #[tokio::test]
    async fn keep_vm_pause_resume_and_destroy_are_idempotent() {
        let mut sb = new_ut_sandbox();
        // No active keep-vm pause but the sandbox is running: a retry after a
        // successful resume must succeed and report that nothing was resumed.
        *sb.state.lock().await = SandBoxState::Normal;
        assert!(!sb.resume_pause_snapshot_keep_vm().await.unwrap());
        assert!(sb.destroy_keep_vm_paused_vm().await.is_ok());
        // An active lease on a non-paused sandbox is cleared without resuming.
        *sb.pause_keep_vm.lock().await =
            Some(std::time::Instant::now() + std::time::Duration::from_secs(30));
        assert!(!sb.resume_pause_snapshot_keep_vm().await.unwrap());
        assert!(sb.pause_keep_vm.lock().await.is_none());
        // A paused sandbox with no lease (VM already destroyed) is rejected.
        *sb.state.lock().await = SandBoxState::Paused;
        assert!(sb.resume_pause_snapshot_keep_vm().await.is_err());
    }

    #[tokio::test]
    async fn pause_to_snapshot_failure_converges_to_exited() {
        let mut sb = new_ut_sandbox();
        let file =
            std::env::temp_dir().join(format!("shim-pause-not-dir-{}", uuid::Uuid::new_v4()));
        std::fs::write(&file, b"x").unwrap();
        assert!(sb
            .pause_vm_to_snapshot(
                file.join("spec").to_str().unwrap(),
                None,
                SnapshotType::Full,
                false
            )
            .await
            .is_err());
        assert_eq!(*sb.state.lock().await, SandBoxState::Exited);
        assert_eq!(sb.exit_info().await.map(|(code, _)| code), Some(255));
        let _ = std::fs::remove_file(file);
    }

    #[tokio::test]
    async fn kill_container_on_exited_sandbox_is_idempotent_for_kill_signals() {
        let (client_fd, _peer_fd) = socketpair(
            AddressFamily::Unix,
            SockType::Stream,
            None,
            SockFlag::empty(),
        )
        .unwrap();
        let client = ttrpc::r#async::Client::new(client_fd.into_raw_fd());
        let agent_client = Arc::new(Mutex::new(agent_ttrpc::AgentServiceClient::new(client)));
        let (tx, _) = channel::<(String, Box<dyn MessageDyn>)>(128);
        let container = Container::new(
            "ut".into(),
            "ut".into(),
            SpecBuilder::default().build().unwrap(),
            agent_client,
            Log::default(),
            config::Config::default(),
            ContainerInfo::default(),
            tx.clone(),
            false,
        )
        .unwrap();
        let mut sb = SandBox::new("ut".into(), Log::default(), false, tx);
        sb.containers.lock().await.insert("ut".into(), container);
        *sb.state.lock().await = SandBoxState::Exited;
        let (id, empty) = ("ut".to_string(), String::new());
        for sig in [libc::SIGKILL, libc::SIGTERM] {
            sb.kill_container(&id, &empty, sig as u32).await.unwrap();
        }
        assert!(sb
            .kill_container(&id, &empty, libc::SIGINT as u32)
            .await
            .is_err());
    }
}
