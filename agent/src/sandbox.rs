// Copyright (c) 2019 Ant Financial
//
// SPDX-License-Identifier: Apache-2.0
//

use crate::linux_abi::*;
use crate::mount::{get_mount_fs_type, remove_mounts, TYPE_ROOTFS};
use crate::namespace::Namespace;
use crate::netlink::Handle;
use crate::network::Network;
use crate::pci;
use crate::uevent::{Uevent, UeventMatcher};
use crate::watcher::BindWatcher;
use anyhow::{anyhow, Context, Result};
use libc::pid_t;
use oci::Hooks;
use protocols::agent::OnlineCPUMemRequest;
use regex::Regex;
use rustjail::cgroups as rustjail_cgroups;
use rustjail::container::BaseContainer;
use rustjail::container::LinuxContainer;
use rustjail::process::Process;
use slog::Logger;
use std::collections::HashMap;
use std::fs;
use std::future::Future;
use std::time;
use tokio::sync::broadcast::{channel, Sender as BroadcastSender};
use tokio::sync::mpsc::Receiver;
use tokio::sync::oneshot;
use tracing::instrument;

pub const ERR_INVALID_CONTAINER_ID: &str = "Invalid container id";

type UeventWatcher = (Box<dyn UeventMatcher>, oneshot::Sender<Uevent>);

#[derive(Debug)]
pub struct Sandbox {
    pub logger: Logger,
    pub id: String,
    pub hostname: String,
    pub containers: HashMap<String, LinuxContainer>,
    pub network: Network,
    pub mounts: Vec<String>,
    pub container_mounts: HashMap<String, Vec<String>>,
    pub uevent_map: HashMap<String, Uevent>,
    pub uevent_watchers: Vec<Option<UeventWatcher>>,
    pub shared_utsns: Namespace,
    pub shared_ipcns: Namespace,
    pub sandbox_pidns: Option<Namespace>,
    pub storages: HashMap<String, u32>,
    pub virtiofs_mount_lock: std::sync::Arc<tokio::sync::Mutex<()>>,
    pub running: bool,
    pub no_pivot_root: bool,
    pub sender: Option<tokio::sync::oneshot::Sender<i32>>,
    pub rtnl: Handle,
    pub hooks: Option<Hooks>,
    pub event_tx: Option<BroadcastSender<String>>,
    pub bind_watcher: BindWatcher,
    pub pcimap: HashMap<pci::Address, pci::Address>,
}

impl Sandbox {
    #[instrument]
    pub fn new(logger: &Logger) -> Result<Self> {
        let fs_type = get_mount_fs_type("/")?;
        let logger = logger.new(o!("subsystem" => "sandbox"));
        let (tx, _) = channel::<String>(100);
        Ok(Sandbox {
            logger: logger.clone(),
            id: String::new(),
            hostname: String::new(),
            network: Network::new(),
            containers: HashMap::new(),
            mounts: Vec::new(),
            container_mounts: HashMap::new(),
            uevent_map: HashMap::new(),
            uevent_watchers: Vec::new(),
            shared_utsns: Namespace::new(&logger),
            shared_ipcns: Namespace::new(&logger),
            sandbox_pidns: None,
            storages: HashMap::new(),
            virtiofs_mount_lock: std::sync::Arc::new(tokio::sync::Mutex::new(())),
            running: false,
            no_pivot_root: fs_type.eq(TYPE_ROOTFS),
            sender: None,
            rtnl: Handle::new()?,
            hooks: None,
            event_tx: Some(tx),
            bind_watcher: BindWatcher::new(),
            pcimap: HashMap::new(),
        })
    }

    // set_sandbox_storage sets the sandbox level reference
    // counter for the sandbox storage.
    // This method also returns a boolean to let
    // callers know if the storage already existed or not.
    // It will return true if storage is new.
    //
    // It's assumed that caller is calling this method after
    // acquiring a lock on sandbox.
    #[instrument]
    pub fn set_sandbox_storage(&mut self, path: &str) -> bool {
        match self.storages.get_mut(path) {
            None => {
                self.storages.insert(path.to_string(), 1);
                true
            }
            Some(count) => {
                *count += 1;
                false
            }
        }
    }

    // Register a sandbox storage path against `cid` at most once so
    // idempotent retries or multiple bind paths in the same container do not
    // inflate `storages` refcounts, while `do_remove_container` unmounts the
    // guest share once the last referencing container is removed.
    pub fn record_container_storage(&mut self, cid: &str, path: &str) {
        let already_recorded = self
            .container_mounts
            .get(cid)
            .map(|mounts| mounts.iter().any(|m| m == path))
            .unwrap_or(false);
        if !already_recorded {
            self.set_sandbox_storage(path);
            self.container_mounts
                .entry(cid.to_string())
                .or_default()
                .push(path.to_string());
        }
    }

    // unset_sandbox_storage will decrement the sandbox storage
    // reference counter. If there aren't any containers using
    // that sandbox storage, this method will remove the
    // storage reference from the sandbox and return 'true' to
    // let the caller know that they can clean up the storage
    // related directories by calling remove_sandbox_storage
    //
    // It's assumed that caller is calling this method after
    // acquiring a lock on sandbox.
    #[instrument]
    pub fn unset_sandbox_storage(&mut self, path: &str) -> Result<bool> {
        match self.storages.get_mut(path) {
            None => Err(anyhow!("Sandbox storage with path {} not found", path)),
            Some(count) => {
                *count -= 1;
                if *count < 1 {
                    self.storages.remove(path);
                    return Ok(true);
                }
                Ok(false)
            }
        }
    }

    // remove_sandbox_storage removes the sandbox storage if no
    // containers are using that storage.
    //
    // It's assumed that caller is calling this method after
    // acquiring a lock on sandbox.
    #[instrument]
    pub fn remove_sandbox_storage(&self, path: &str) -> Result<()> {
        let mounts = vec![path.to_string()];
        remove_mounts(&mounts)?;
        // "remove_dir" will fail if the mount point is backed by a read-only filesystem.
        // This is the case with the device mapper snapshotter, where we mount the block device directly
        // at the underlying sandbox path which was provided from the base RO kataShared path from the host.
        if let Err(err) = fs::remove_dir(path) {
            warn!(self.logger, "failed to remove dir {}, {:?}", path, err);
        }
        Ok(())
    }

    // unset_and_remove_sandbox_storage unsets the storage from sandbox
    // and if there are no containers using this storage it will
    // remove it from the sandbox.
    //
    // It's assumed that caller is calling this method after
    // acquiring a lock on sandbox.
    #[instrument]
    pub fn unset_and_remove_sandbox_storage(&mut self, path: &str) -> Result<()> {
        if self.unset_sandbox_storage(path)? {
            return self.remove_sandbox_storage(path);
        }

        Ok(())
    }

    #[instrument]
    pub async fn setup_shared_namespaces(&mut self) -> Result<bool> {
        // Set up shared IPC namespace
        self.shared_ipcns = Namespace::new(&self.logger)
            .get_ipc()
            .setup()
            .await
            .context("Failed to setup persistent IPC namespace")?;

        // // Set up shared UTS namespace
        self.shared_utsns = Namespace::new(&self.logger)
            .get_uts(self.hostname.as_str())
            .setup()
            .await
            .context("Failed to setup persistent UTS namespace")?;

        Ok(true)
    }

    pub fn add_container(&mut self, c: LinuxContainer) {
        self.containers.insert(c.id.clone(), c);
    }

    #[instrument]
    pub fn update_shared_pidns(&mut self, c: &LinuxContainer) -> Result<()> {
        // Populate the shared pid path only if this is an infra container and
        // sandbox_pidns has not been passed in the create_sandbox request.
        // This means a separate pause process has not been created. We treat the
        // first container created as the infra container in that case
        // and use its pid namespace in case pid namespace needs to be shared.
        if self.sandbox_pidns.is_none() && self.containers.is_empty() {
            let init_pid = c.init_process_pid;
            if init_pid == -1 {
                return Err(anyhow!(
                    "Failed to setup pid namespace: init container pid is -1"
                ));
            }

            let mut pid_ns = Namespace::new(&self.logger).get_pid();
            pid_ns.path = format!("/proc/{}/ns/pid", init_pid);

            self.sandbox_pidns = Some(pid_ns);
        }

        Ok(())
    }

    pub fn get_container(&mut self, id: &str) -> Option<&mut LinuxContainer> {
        self.containers.get_mut(id)
    }

    pub fn find_process(&mut self, pid: pid_t) -> Option<&mut Process> {
        for (_, c) in self.containers.iter_mut() {
            if c.processes.get(&pid).is_some() {
                return c.processes.get_mut(&pid);
            }
        }

        None
    }

    pub fn find_container_process(&mut self, cid: &str, eid: &str) -> Result<&mut Process> {
        let ctr = self
            .get_container(cid)
            .ok_or_else(|| anyhow!(ERR_INVALID_CONTAINER_ID))?;

        if eid.is_empty() {
            return ctr
                .processes
                .get_mut(&ctr.init_process_pid)
                .ok_or_else(|| anyhow!("cannot find init process!"));
        }

        ctr.get_process(eid).map_err(|_| anyhow!("Invalid exec id"))
    }

    /*
    #[instrument]
    pub async fn destroy(&mut self) -> Result<()> {
        for ctr in self.containers.values_mut() {
            ctr.destroy().await?;
        }
        Ok(())
    }*/

    #[instrument]
    pub fn apply_online_cpu_memory_to_containers(&self, req: &OnlineCPUMemRequest) -> Result<()> {
        if !req.cpu_only {
            if let Some(new_limit) = read_memtotal_bytes().and_then(envd_cgroup_memory_limit_bytes)
            {
                for ctr in self.containers.values() {
                    refresh_container_envd_memory_cgroups(&self.logger, ctr, new_limit);
                }
            }
        }

        if req.nb_cpus == 0 && req.target_cpus == 0 {
            return Ok(());
        }

        let guest_cpuset = rustjail_cgroups::fs::get_guest_cpuset()?;

        for (_, ctr) in self.containers.iter() {
            let container_cpuset = ctr
                .config
                .spec
                .as_ref()
                .and_then(|s| s.linux.as_ref())
                .and_then(|l| l.resources.as_ref())
                .and_then(|r| r.cpu.as_ref())
                .map(|c| c.cpus.as_str())
                .unwrap_or("");

            if let Some(cg) = ctr.cgroup_manager.as_ref() {
                info!(self.logger, "updating {}", ctr.id.as_str());
                cg.update_cpuset_path(guest_cpuset.as_str(), container_cpuset)?;
            }
        }

        Ok(())
    }

    #[instrument]
    pub async fn run_oom_event_monitor(&self, mut rx: Receiver<String>, container_id: String) {
        let logger = self.logger.clone();

        if self.event_tx.is_none() {
            error!(
                logger,
                "sandbox.event_tx not found in run_oom_event_monitor"
            );
            return;
        }

        let tx = self.event_tx.as_ref().unwrap().clone();

        tokio::spawn(async move {
            loop {
                let event = rx.recv().await;
                // None means the container has exited,
                // and sender in OOM notifier is dropped.
                if event.is_none() {
                    return;
                }
                info!(logger, "got an OOM event {:?}", event);

                let _ = tx
                    .send(container_id.clone())
                    .map_err(|e| error!(logger, "failed to send message: {:?}", e));
            }
        });
    }
}

#[instrument]
fn online_resources(logger: &Logger, path: &str, pattern: &str, num: i32) -> Result<i32> {
    let mut count = 0;
    let re = Regex::new(pattern)?;

    for e in fs::read_dir(path)? {
        let entry = e?;
        let tmpname = entry.file_name();
        let name = tmpname.to_str().unwrap();
        let p = entry.path();

        if re.is_match(name) {
            let file = format!("{}/{}", p.to_str().unwrap(), SYSFS_ONLINE_FILE);
            info!(logger, "{}", file.as_str());

            let c = fs::read_to_string(file.as_str());
            if c.is_err() {
                continue;
            }
            let c = c.unwrap();

            if c.trim().contains('0') {
                let r = fs::write(file.as_str(), "1");
                if r.is_err() {
                    continue;
                }
                count += 1;

                if num > 0 && count == num {
                    break;
                }
            }
        }
    }

    if num > 0 {
        return Ok(count);
    }

    Ok(0)
}

// max wait for all CPUs to online will use 50 * 100 = 5 seconds.
const ONLINE_CPUMEM_WATI_MILLIS: u64 = 50;
const ONLINE_CPUMEM_MAX_RETRIES: u32 = 100;

// Fallback quiet-pass thresholds when target_memory_bytes is unavailable
// (legacy shim or unreadable sysfs block_size_bytes):
// - After observing at least one block onlined or MemTotal growth, two
//   consecutive quiet passes confirm ACPI DIMM delivery has settled.
// - Before observing any change, wait 10 quiet passes (~500 ms) so delayed
//   ACPI memory-add workqueues do not cause an early exit while still
//   bounding latency when the kernel auto-onlined blocks before the RPC.
const MEMORY_SETTLE_QUIET_PASSES_AFTER_CHANGE: u32 = 2;
const MEMORY_SETTLE_QUIET_PASSES_BEFORE_CHANGE: u32 = 10;

fn parse_cpu_list_count(cpu_list: &str) -> Option<u32> {
    let trimmed = cpu_list.trim();
    if trimmed.is_empty() {
        return None;
    }
    let mut total = 0u32;
    for part in trimmed.split(',') {
        let part = part.trim();
        if part.is_empty() {
            return None;
        }
        if let Some((start, end)) = part.split_once('-') {
            let start = start.trim().parse::<u32>().ok()?;
            let end = end.trim().parse::<u32>().ok()?;
            if end < start {
                return None;
            }
            let span = end.checked_sub(start)?.checked_add(1)?;
            total = total.checked_add(span)?;
        } else {
            let _ = part.parse::<u32>().ok()?;
            total = total.checked_add(1)?;
        }
    }
    Some(total)
}

fn read_online_cpu_count_from(sysfs_cpu_dir: &str) -> Option<u32> {
    let raw = fs::read_to_string(format!("{}/online", sysfs_cpu_dir)).ok()?;
    parse_cpu_list_count(&raw)
}

fn read_online_cpu_count() -> Option<u32> {
    read_online_cpu_count_from(SYSFS_CPU_ONLINE_PATH)
}

#[instrument]
pub async fn online_cpu_memory_resources(logger: &Logger, req: &OnlineCPUMemRequest) -> Result<()> {
    if req.nb_cpus > 0 || req.target_cpus > 0 {
        online_cpus(logger, req.nb_cpus as i32, req.target_cpus).await?;
    }

    if !req.cpu_only {
        let target_memory_bytes = req.target_memory_mb.saturating_mul(1024 * 1024);
        online_memory(logger, target_memory_bytes).await?;
    }

    Ok(())
}

async fn online_cpus_to_target<FOnline, FCount, FSleep, Fut>(
    target_cpus: u32,
    fallback_delta: i32,
    mut online_once: FOnline,
    mut count_online: FCount,
    mut sleep_once: FSleep,
    max_retries: u32,
) -> Result<u32>
where
    FOnline: FnMut(i32) -> Result<i32>,
    FCount: FnMut() -> Option<u32>,
    FSleep: FnMut() -> Fut,
    Fut: Future<Output = ()>,
{
    for i in 0..max_retries {
        let current = count_online();
        if let Some(cur) = current.filter(|&cur| cur >= target_cpus) {
            return Ok(cur);
        }
        let missing = current
            .map(|cur| target_cpus.saturating_sub(cur).max(1) as i32)
            .unwrap_or_else(|| fallback_delta.max(1));
        let _ = online_once(missing)?;
        if let Some(cur) = count_online().filter(|&cur| cur >= target_cpus) {
            return Ok(cur);
        }
        if i + 1 < max_retries {
            sleep_once().await;
        }
    }
    Err(anyhow!(
        "failed to online CPUs to target {} after {} retries (online: {:?})",
        target_cpus,
        max_retries,
        count_online()
    ))
}

async fn online_cpus_delta<FOnline, FSleep, Fut>(
    nb_cpus: i32,
    mut online_once: FOnline,
    mut sleep_once: FSleep,
    max_retries: u32,
) -> Result<u32>
where
    FOnline: FnMut(i32) -> Result<i32>,
    FSleep: FnMut() -> Fut,
    Fut: Future<Output = ()>,
{
    if nb_cpus <= 0 {
        return Ok(0);
    }
    let mut onlined_count = 0i32;
    for i in 0..max_retries {
        onlined_count += online_once(nb_cpus - onlined_count)?;
        if onlined_count >= nb_cpus {
            return Ok(onlined_count as u32);
        }
        if i + 1 < max_retries {
            sleep_once().await;
        }
    }
    Err(anyhow!(
        "failed to online {} CPU(s) after {} retries",
        nb_cpus,
        max_retries
    ))
}

#[instrument]
async fn online_cpus(logger: &Logger, num: i32, target_cpus: u32) -> Result<u32> {
    let interval = time::Duration::from_millis(ONLINE_CPUMEM_WATI_MILLIS);
    let online_once =
        |missing| online_resources(logger, SYSFS_CPU_ONLINE_PATH, r"cpu[0-9]+", missing);
    let result = if target_cpus > 0 {
        online_cpus_to_target(
            target_cpus,
            num,
            online_once,
            read_online_cpu_count,
            || tokio::time::sleep(interval),
            ONLINE_CPUMEM_MAX_RETRIES,
        )
        .await?
    } else {
        online_cpus_delta(
            num,
            online_once,
            || tokio::time::sleep(interval),
            ONLINE_CPUMEM_MAX_RETRIES,
        )
        .await?
    };
    info!(
        logger,
        "online CPUs completed (requested delta={}, target={}, online={})",
        num,
        target_cpus,
        result
    );
    Ok(result)
}

fn read_online_memory_bytes_from(sysfs_mem_dir: &str) -> Option<u64> {
    let block_size_raw = fs::read_to_string(format!("{}/block_size_bytes", sysfs_mem_dir)).ok()?;
    let block_size_str = block_size_raw.trim();
    let block_size_hex = block_size_str
        .strip_prefix("0x")
        .or_else(|| block_size_str.strip_prefix("0X"))
        .unwrap_or(block_size_str);
    let block_size = u64::from_str_radix(block_size_hex, 16).ok()?;
    if block_size == 0 {
        return None;
    }

    let mut online_blocks = 0u64;
    for entry in fs::read_dir(sysfs_mem_dir).ok()? {
        let entry = entry.ok()?;
        let name = entry.file_name();
        let Some(name) = name.to_str() else {
            continue;
        };
        let Some(suffix) = name.strip_prefix("memory") else {
            continue;
        };
        if suffix.is_empty() || !suffix.bytes().all(|b| b.is_ascii_digit()) {
            continue;
        }
        let online_path = entry.path().join(SYSFS_ONLINE_FILE);
        if let Ok(state) = fs::read_to_string(online_path) {
            if state.trim() == "1" {
                online_blocks += 1;
            }
        }
    }
    online_blocks.checked_mul(block_size)
}

fn read_online_memory_bytes() -> Option<u64> {
    read_online_memory_bytes_from(SYSFS_MEMORY_ONLINE_PATH)
}

fn read_memtotal_bytes() -> Option<u64> {
    fs::read_to_string("/proc/meminfo")
        .ok()
        .as_deref()
        .and_then(parse_memtotal_bytes)
}

async fn online_memory_to_target<FOnline, FOnlineBytes, FSleep, Fut>(
    target_memory_bytes: u64,
    mut online_once: FOnline,
    mut read_online_bytes: FOnlineBytes,
    mut sleep_once: FSleep,
    max_retries: u32,
) -> Result<()>
where
    FOnline: FnMut() -> Result<i32>,
    FOnlineBytes: FnMut() -> Option<u64>,
    FSleep: FnMut() -> Fut,
    Fut: Future<Output = ()>,
{
    for i in 0..max_retries {
        if read_online_bytes().is_some_and(|b| b >= target_memory_bytes) {
            return Ok(());
        }
        let _ = online_once()?;
        if read_online_bytes().is_some_and(|b| b >= target_memory_bytes) {
            return Ok(());
        }
        if i + 1 < max_retries {
            sleep_once().await;
        }
    }
    Err(anyhow!(
        "failed to online memory to target {} bytes after {} retries (online: {:?})",
        target_memory_bytes,
        max_retries,
        read_online_bytes()
    ))
}

async fn online_memory_legacy_settle<FOnline, FMem, FSleep, Fut>(
    mut online_once: FOnline,
    mut read_memtotal: FMem,
    mut sleep_once: FSleep,
    max_retries: u32,
) -> Result<bool>
where
    FOnline: FnMut() -> Result<i32>,
    FMem: FnMut() -> Option<u64>,
    FSleep: FnMut() -> Fut,
    Fut: Future<Output = ()>,
{
    let mut prev_total = read_memtotal();
    let mut ever_observed_change = false;
    let mut stable_passes = 0u32;
    for i in 0..max_retries {
        let onlined = online_once()?;
        let cur_total = read_memtotal();
        let grew = matches!((prev_total, cur_total), (Some(prev), Some(cur)) if cur > prev);
        prev_total = cur_total;
        if onlined > 0 || grew {
            ever_observed_change = true;
            stable_passes = 0;
        } else {
            stable_passes += 1;
            let required_quiet = if ever_observed_change {
                MEMORY_SETTLE_QUIET_PASSES_AFTER_CHANGE
            } else {
                MEMORY_SETTLE_QUIET_PASSES_BEFORE_CHANGE
            };
            if stable_passes >= required_quiet {
                return Ok(true);
            }
        }
        if i + 1 < max_retries {
            sleep_once().await;
        }
    }
    Ok(false)
}

#[instrument]
async fn online_memory(logger: &Logger, target_memory_bytes: u64) -> Result<()> {
    let interval = time::Duration::from_millis(ONLINE_CPUMEM_WATI_MILLIS);
    let online_once =
        || online_resources(logger, SYSFS_MEMORY_ONLINE_PATH, r"memory[0-9]+", i32::MAX);

    if target_memory_bytes > 0 && read_online_memory_bytes().is_some() {
        return online_memory_to_target(
            target_memory_bytes,
            online_once,
            read_online_memory_bytes,
            || tokio::time::sleep(interval),
            ONLINE_CPUMEM_MAX_RETRIES,
        )
        .await;
    }

    let settled = online_memory_legacy_settle(
        online_once,
        read_memtotal_bytes,
        || tokio::time::sleep(interval),
        ONLINE_CPUMEM_MAX_RETRIES,
    )
    .await?;
    if !settled {
        warn!(
            logger,
            "online_memory did not settle after {} retries (target_bytes={}, online_bytes={:?})",
            ONLINE_CPUMEM_MAX_RETRIES,
            target_memory_bytes,
            read_online_memory_bytes()
        );
    }
    Ok(())
}

// Compatibility shim for upstream Go E2B envd (e.g. v0.5.x, or newer releases
// launched with `-isnotfc`, which disables upstream envd's own memlimit
// watcher). Those daemons write `memory.max`/`memory.high` once at template
// boot using `total - min(total / 8, 128 MiB)` under `user` and `ptys`.
// CubeSandbox's own `cube-envd` refreshes its child cgroups independently when
// `MemTotal` changes; once all images migrate to `cube-envd`, this helper can
// be removed.
const ENVD_MEMORY_RESERVE_CAP_BYTES: u64 = 128 * 1024 * 1024;
const ENVD_MEMORY_CHILD_CGROUPS: &[&str] = &["user", "ptys"];
const ENVD_MEMORY_LIMIT_FILES: &[&str] = &["memory.max", "memory.high"];

fn parse_memtotal_bytes(meminfo: &str) -> Option<u64> {
    meminfo
        .lines()
        .find_map(|line| line.strip_prefix("MemTotal:"))
        .and_then(|line| line.split_whitespace().next())
        .and_then(|value| value.parse::<u64>().ok())
        .and_then(|kib| kib.checked_mul(1024))
}

fn envd_cgroup_memory_limit_bytes(total_bytes: u64) -> Option<u64> {
    let reserve = (total_bytes / 8).min(ENVD_MEMORY_RESERVE_CAP_BYTES);
    total_bytes.checked_sub(reserve).filter(|&v| v > 0)
}

fn raise_envd_cgroup_memory_limits_in_dir(
    logger: &Logger,
    ctr_cg_dir: &std::path::Path,
    new_limit: u64,
) {
    let new_limit_str = new_limit.to_string();
    for child in ENVD_MEMORY_CHILD_CGROUPS {
        let child_dir = ctr_cg_dir.join(child);
        if !child_dir.is_dir() {
            continue;
        }
        for file_name in ENVD_MEMORY_LIMIT_FILES {
            let file_path = child_dir.join(file_name);
            let current = match fs::read_to_string(&file_path) {
                Ok(content) => content,
                Err(_) => continue,
            };
            let current_limit = match current.trim().parse::<u64>() {
                Ok(v) => v,
                Err(_) => continue,
            };
            if current_limit < new_limit {
                if let Err(err) = fs::write(&file_path, &new_limit_str) {
                    warn!(
                        logger,
                        "failed to raise envd cgroup limit {}: {}",
                        file_path.display(),
                        err
                    );
                } else {
                    info!(
                        logger,
                        "raised envd cgroup limit {}: {} -> {}",
                        file_path.display(),
                        current_limit,
                        new_limit
                    );
                }
            }
        }
    }
}

fn refresh_container_envd_memory_cgroups(logger: &Logger, ctr: &LinuxContainer, new_limit: u64) {
    let cg = match ctr.cgroup_manager.as_ref() {
        Some(cg) => cg,
        None => return,
    };
    let cg_path = match cg.get_cg_path("memory") {
        Some(path) => path,
        None => return,
    };
    raise_envd_cgroup_memory_limits_in_dir(logger, std::path::Path::new(&cg_path), new_limit);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{mount::baremount, skip_if_no_cap, skip_if_no_cgroupfs, skip_if_not_root};
    use anyhow::{anyhow, Error};
    use capctl::caps::Cap;
    use nix::mount::MsFlags;
    use oci::{Linux, Root, Spec};
    use rustjail::container::LinuxContainer;
    use rustjail::process::Process;
    use rustjail::specconv::CreateOpts;
    use slog::Logger;
    use std::fs::{self, File};
    use std::io::prelude::*;
    use std::path::Path;
    use tempfile::{tempdir, Builder, TempDir};

    fn bind_mount(src: &str, dst: &str, logger: &Logger) -> Result<(), Error> {
        let src_path = Path::new(src);
        let dst_path = Path::new(dst);

        baremount(src_path, dst_path, "bind", MsFlags::MS_BIND, "", logger)
    }

    use serial_test::serial;

    #[tokio::test]
    #[serial]
    async fn set_sandbox_storage() {
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();

        let tmpdir = Builder::new().tempdir().unwrap();
        let tmpdir_path = tmpdir.path().to_str().unwrap();

        // Add a new sandbox storage
        let new_storage = s.set_sandbox_storage(tmpdir_path);

        // Check the reference counter
        let ref_count = s.storages[tmpdir_path];
        assert_eq!(
            ref_count, 1,
            "Invalid refcount, got {} expected 1.",
            ref_count
        );
        assert!(new_storage);

        // Use the existing sandbox storage
        let new_storage = s.set_sandbox_storage(tmpdir_path);
        assert!(!new_storage, "Should be false as already exists.");

        // Since we are using existing storage, the reference counter
        // should be 2 by now.
        let ref_count = s.storages[tmpdir_path];
        assert_eq!(
            ref_count, 2,
            "Invalid refcount, got {} expected 2.",
            ref_count
        );
    }

    #[tokio::test]
    #[serial]
    async fn remove_sandbox_storage() {
        skip_if_not_root!();
        // The test performs a real bind mount, needing CAP_SYS_ADMIN.
        skip_if_no_cap!(Cap::SYS_ADMIN);

        let logger = slog::Logger::root(slog::Discard, o!());
        let s = Sandbox::new(&logger).unwrap();

        let tmpdir = Builder::new().tempdir().unwrap();
        let tmpdir_path = tmpdir.path().to_str().unwrap();

        let srcdir = Builder::new()
            .prefix("src")
            .tempdir_in(tmpdir_path)
            .unwrap();
        let srcdir_path = srcdir.path().to_str().unwrap();

        let destdir = Builder::new()
            .prefix("dest")
            .tempdir_in(tmpdir_path)
            .unwrap();
        let destdir_path = destdir.path().to_str().unwrap();

        let emptydir = Builder::new()
            .prefix("empty")
            .tempdir_in(tmpdir_path)
            .unwrap();

        assert!(
            s.remove_sandbox_storage(srcdir_path).is_err(),
            "Expect Err as the directory is not a mountpoint"
        );

        assert!(s.remove_sandbox_storage("").is_err());

        let invalid_dir = emptydir.path().join("invalid");

        assert!(s
            .remove_sandbox_storage(invalid_dir.to_str().unwrap())
            .is_err());

        assert!(bind_mount(srcdir_path, destdir_path, &logger).is_ok());

        assert!(s.remove_sandbox_storage(destdir_path).is_ok());
    }

    #[tokio::test]
    #[serial]
    async fn unset_and_remove_sandbox_storage() {
        skip_if_not_root!();
        // The test performs a real bind mount, needing CAP_SYS_ADMIN.
        skip_if_no_cap!(Cap::SYS_ADMIN);

        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();

        assert!(
            s.unset_and_remove_sandbox_storage("/tmp/testEphePath")
                .is_err(),
            "Should fail because sandbox storage doesn't exist"
        );

        let tmpdir = Builder::new().tempdir().unwrap();
        let tmpdir_path = tmpdir.path().to_str().unwrap();

        let srcdir = Builder::new()
            .prefix("src")
            .tempdir_in(tmpdir_path)
            .unwrap();
        let srcdir_path = srcdir.path().to_str().unwrap();

        let destdir = Builder::new()
            .prefix("dest")
            .tempdir_in(tmpdir_path)
            .unwrap();
        let destdir_path = destdir.path().to_str().unwrap();

        assert!(bind_mount(srcdir_path, destdir_path, &logger).is_ok());

        assert!(s.set_sandbox_storage(destdir_path));
        assert!(s.unset_and_remove_sandbox_storage(destdir_path).is_ok());

        let other_dir_str;
        {
            // Create another folder in a separate scope to ensure that is
            // deleted
            let other_dir = Builder::new()
                .prefix("dir")
                .tempdir_in(tmpdir_path)
                .unwrap();
            let other_dir_path = other_dir.path().to_str().unwrap();
            other_dir_str = other_dir_path.to_string();

            assert!(s.set_sandbox_storage(other_dir_path));
        }

        assert!(s.unset_and_remove_sandbox_storage(&other_dir_str).is_err());
    }

    #[tokio::test]
    #[serial]
    async fn unset_sandbox_storage() {
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();

        let storage_path = "/tmp/testEphe";

        // Add a new sandbox storage
        assert!(s.set_sandbox_storage(storage_path));
        // Use the existing sandbox storage
        assert!(
            !s.set_sandbox_storage(storage_path),
            "Expects false as the storage is not new."
        );

        assert!(
            !s.unset_sandbox_storage(storage_path).unwrap(),
            "Expects false as there is still a storage."
        );

        // Reference counter should decrement to 1.
        let ref_count = s.storages[storage_path];
        assert_eq!(
            ref_count, 1,
            "Invalid refcount, got {} expected 1.",
            ref_count
        );

        assert!(
            s.unset_sandbox_storage(storage_path).unwrap(),
            "Expects true as there is still a storage."
        );

        // Since no container is using this sandbox storage anymore
        // there should not be any reference in sandbox struct
        // for the given storage
        assert!(
            !s.storages.contains_key(storage_path),
            "The storages map should not contain the key {}",
            storage_path
        );

        // If no container is using the sandbox storage, the reference
        // counter for it should not exist.
        assert!(
            s.unset_sandbox_storage(storage_path).is_err(),
            "Expects false as the reference counter should no exist."
        );
    }

    #[tokio::test]
    #[serial]
    async fn record_container_storage_is_idempotent_per_container() {
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();
        let path = "/run/virtiofs/vol1";

        s.record_container_storage("c1", path);
        s.record_container_storage("c1", path);
        assert_eq!(s.storages.get(path), Some(&1));
        assert_eq!(s.container_mounts.get("c1").unwrap().len(), 1);

        s.record_container_storage("c2", path);
        assert_eq!(s.storages.get(path), Some(&2));

        assert!(!s.unset_sandbox_storage(path).unwrap());
        assert!(s.unset_sandbox_storage(path).unwrap());
    }

    fn create_dummy_opts() -> CreateOpts {
        let root = Root {
            path: String::from("/"),
            ..Default::default()
        };

        let spec = Spec {
            linux: Some(Linux::default()),
            root: Some(root),
            ..Default::default()
        };

        CreateOpts {
            cgroup_name: "".to_string(),
            use_systemd_cgroup: false,
            no_pivot_root: false,
            no_new_keyring: false,
            spec: Some(spec),
            rootless_euid: false,
            rootless_cgroup: false,
        }
    }

    fn create_linuxcontainer() -> (LinuxContainer, TempDir) {
        // Create a temporal directory
        let dir = tempdir()
            .map_err(|e| anyhow!(e).context("tempdir failed"))
            .unwrap();

        // Create a new container
        (
            LinuxContainer::new(
                "some_id",
                dir.path().join("rootfs").to_str().unwrap(),
                create_dummy_opts(),
                &slog_scope::logger(),
            )
            .unwrap(),
            dir,
        )
    }

    #[tokio::test]
    #[serial]
    async fn get_container_entry_exist() {
        // create_linuxcontainer builds a cgroup, needing a writable cgroupfs.
        skip_if_no_cgroupfs!();
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();
        let (linux_container, _root) = create_linuxcontainer();

        s.containers
            .insert("testContainerID".to_string(), linux_container);
        let cnt = s.get_container("testContainerID");
        assert!(cnt.is_some());
    }

    #[tokio::test]
    #[serial]
    async fn get_container_no_entry() {
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();

        let cnt = s.get_container("testContainerID");
        assert!(cnt.is_none());
    }

    #[tokio::test]
    #[serial]
    async fn add_and_get_container() {
        // create_linuxcontainer builds a cgroup, needing a writable cgroupfs.
        skip_if_no_cgroupfs!();
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();
        let (linux_container, _root) = create_linuxcontainer();

        s.add_container(linux_container);
        assert!(s.get_container("some_id").is_some());
    }

    #[tokio::test]
    #[serial]
    async fn update_shared_pidns() {
        // create_linuxcontainer builds a cgroup, needing a writable cgroupfs.
        skip_if_no_cgroupfs!();
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();
        let test_pid = 9999;

        let (mut linux_container, _root) = create_linuxcontainer();
        linux_container.init_process_pid = test_pid;

        s.update_shared_pidns(&linux_container).unwrap();

        assert!(s.sandbox_pidns.is_some());

        let ns_path = format!("/proc/{}/ns/pid", test_pid);
        assert_eq!(s.sandbox_pidns.unwrap().path, ns_path);
    }

    #[tokio::test]
    #[serial]
    async fn add_guest_hooks() {
        // Directory-based guest hook scanning (add_hooks) is not implemented,
        // so a freshly created Sandbox carries no hooks. Once add_hooks lands,
        // rebuild the prestart/poststop fixture directories and assert they are
        // discovered here.
        let logger = slog::Logger::root(slog::Discard, o!());
        let s = Sandbox::new(&logger).unwrap();
        assert!(s.hooks.is_none());
    }

    #[tokio::test]
    async fn test_find_container_process() {
        // create_linuxcontainer builds a cgroup, needing a writable cgroupfs.
        skip_if_no_cgroupfs!();
        let logger = slog::Logger::root(slog::Discard, o!());
        let mut s = Sandbox::new(&logger).unwrap();
        let cid = "container-123";

        let (mut linux_container, _root) = create_linuxcontainer();
        linux_container.init_process_pid = 1;
        linux_container.id = cid.to_string();
        // add init process
        linux_container.processes.insert(
            1,
            Process::new(&logger, &oci::Process::default(), "1", true, 1).unwrap(),
        );
        // add exec process
        linux_container.processes.insert(
            123,
            Process::new(&logger, &oci::Process::default(), "exec-123", false, 1).unwrap(),
        );

        s.add_container(linux_container);

        // empty exec-id will return init process
        let p = s.find_container_process(cid, "");
        assert!(p.is_ok(), "Expecting Ok, Got {:?}", p);
        let p = p.unwrap();
        assert_eq!("1", p.exec_id, "exec_id should be 1");
        assert!(p.init, "init flag should be true");

        // get exist exec-id will return the exec process
        let p = s.find_container_process(cid, "exec-123");
        assert!(p.is_ok(), "Expecting Ok, Got {:?}", p);
        let p = p.unwrap();
        assert_eq!("exec-123", p.exec_id, "exec_id should be exec-123");
        assert!(!p.init, "init flag should be false");

        // get not exist exec-id will return error
        let p = s.find_container_process(cid, "exec-456");
        assert!(p.is_err(), "Expecting Error, Got {:?}", p);

        // container does not exist
        let p = s.find_container_process("not-exist-cid", "");
        assert!(p.is_err(), "Expecting Error, Got {:?}", p);
    }

    #[tokio::test]
    async fn test_find_process() {
        // create_linuxcontainer builds a cgroup, needing a writable cgroupfs.
        skip_if_no_cgroupfs!();
        let logger = slog::Logger::root(slog::Discard, o!());

        let test_pids = [std::i32::MIN, -1, 0, 1, std::i32::MAX];

        for test_pid in test_pids {
            let mut s = Sandbox::new(&logger).unwrap();
            let (mut linux_container, _root) = create_linuxcontainer();

            let mut test_process = Process::new(
                &logger,
                &oci::Process::default(),
                "this_is_a_test_process",
                true,
                1,
            )
            .unwrap();
            // processes interally only have pids when manually set
            test_process.pid = test_pid;

            linux_container.processes.insert(test_pid, test_process);

            s.add_container(linux_container);

            let find_result = s.find_process(test_pid);

            // test first if it finds anything
            assert!(find_result.is_some(), "Should be able to find a process");

            let found_process = find_result.unwrap();

            // then test if it founds the correct process
            assert_eq!(
                found_process.pid, test_pid,
                "Should be able to find correct process"
            );
        }

        // to test for nonexistent pids, any pid that isn't the one set
        // above should work, as linuxcontainer starts with no processes
        let mut s = Sandbox::new(&logger).unwrap();

        let nonexistent_test_pid = 1234;

        let find_result = s.find_process(nonexistent_test_pid);

        assert!(
            find_result.is_none(),
            "Shouldn't find a process for non existent pid"
        );
    }

    #[tokio::test]
    async fn test_online_resources() {
        #[derive(Debug, Default)]
        struct TestFile {
            name: String,
            content: String,
        }

        #[derive(Debug, Default)]
        struct TestDirectory<'a> {
            name: String,
            files: &'a [TestFile],
        }

        #[derive(Debug)]
        struct TestData<'a> {
            directory_autogen_name: String,
            number_autogen_directories: u32,

            extra_directories: &'a [TestDirectory<'a>],
            pattern: String,
            to_enable: i32,

            result: Result<i32>,
        }

        impl Default for TestData<'_> {
            fn default() -> Self {
                TestData {
                    directory_autogen_name: Default::default(),
                    number_autogen_directories: Default::default(),
                    extra_directories: Default::default(),
                    pattern: Default::default(),
                    to_enable: Default::default(),
                    result: Ok(Default::default()),
                }
            }
        }

        let tests = &[
            // 4 well formed directories, request enabled 4,
            // correct result 4 enabled, should pass
            TestData {
                directory_autogen_name: String::from("cpu"),
                number_autogen_directories: 4,
                pattern: String::from(r"cpu[0-9]+"),
                to_enable: 4,
                result: Ok(4),
                ..Default::default()
            },
            // 0 well formed directories, request enabled 4,
            // correct result 0 enabled, should pass
            TestData {
                number_autogen_directories: 0,
                to_enable: 4,
                result: Ok(0),
                ..Default::default()
            },
            // 10 well formed directories, request enabled 4,
            // correct result 4 enabled, should pass
            TestData {
                directory_autogen_name: String::from("cpu"),
                number_autogen_directories: 10,
                pattern: String::from(r"cpu[0-9]+"),
                to_enable: 4,
                result: Ok(4),
                ..Default::default()
            },
            // 0 well formed directories, request enabled 0,
            // correct result 0 enabled, should pass
            TestData {
                number_autogen_directories: 0,
                pattern: String::from(r"cpu[0-9]+"),
                to_enable: 0,
                result: Ok(0),
                ..Default::default()
            },
            // 4 well formed directories, 1 malformed (no online file),
            // request enable 5, correct result 4
            TestData {
                directory_autogen_name: String::from("cpu"),
                number_autogen_directories: 4,
                pattern: String::from(r"cpu[0-9]+"),
                extra_directories: &[TestDirectory {
                    name: String::from("cpu4"),
                    files: &[],
                }],
                to_enable: 5,
                result: Ok(4),
            },
            // 3 malformed directories (no online files),
            // request enable 3, correct result 0
            TestData {
                pattern: String::from(r"cpu[0-9]+"),
                extra_directories: &[
                    TestDirectory {
                        name: String::from("cpu0"),
                        files: &[],
                    },
                    TestDirectory {
                        name: String::from("cpu1"),
                        files: &[],
                    },
                    TestDirectory {
                        name: String::from("cpu2"),
                        files: &[],
                    },
                ],
                to_enable: 3,
                result: Ok(0),
                ..Default::default()
            },
            // 1 malformed directories (online file with content "1"),
            // request enable 1, correct result 0
            TestData {
                pattern: String::from(r"cpu[0-9]+"),
                extra_directories: &[TestDirectory {
                    name: String::from("cpu0"),
                    files: &[TestFile {
                        name: SYSFS_ONLINE_FILE.to_string(),
                        content: String::from("1"),
                    }],
                }],
                to_enable: 1,
                result: Ok(0),
                ..Default::default()
            },
            // 2 well formed directories, 1 malformed (online file with content "1"),
            // request enable 3, correct result 2
            TestData {
                directory_autogen_name: String::from("cpu"),
                number_autogen_directories: 2,
                pattern: String::from(r"cpu[0-9]+"),
                extra_directories: &[TestDirectory {
                    name: String::from("cpu2"),
                    files: &[TestFile {
                        name: SYSFS_ONLINE_FILE.to_string(),
                        content: String::from("1"),
                    }],
                }],
                to_enable: 3,
                result: Ok(2),
            },
        ];

        let logger = slog::Logger::root(slog::Discard, o!());
        let tmpdir = Builder::new().tempdir().unwrap();
        let tmpdir_path = tmpdir.path().to_str().unwrap();

        for (i, d) in tests.iter().enumerate() {
            let current_test_dir_path = format!("{}/test_{}", tmpdir_path, i);
            fs::create_dir(&current_test_dir_path).unwrap();

            // create numbered directories and fill using root name
            for j in 0..d.number_autogen_directories {
                let subdir_path = format!(
                    "{}/{}{}",
                    current_test_dir_path, d.directory_autogen_name, j
                );
                let subfile_path = format!("{}/{}", subdir_path, SYSFS_ONLINE_FILE);
                fs::create_dir(&subdir_path).unwrap();
                let mut subfile = File::create(subfile_path).unwrap();
                subfile.write_all(b"0").unwrap();
            }
            // create extra directories and fill to specification
            for j in d.extra_directories {
                let subdir_path = format!("{}/{}", current_test_dir_path, j.name);
                fs::create_dir(&subdir_path).unwrap();
                for file in j.files {
                    let subfile_path = format!("{}/{}", subdir_path, file.name);
                    let mut subfile = File::create(&subfile_path).unwrap();
                    subfile.write_all(file.content.as_bytes()).unwrap();
                }
            }

            // run created directory structure against online_resources
            let result = online_resources(&logger, &current_test_dir_path, &d.pattern, d.to_enable);

            let mut msg = format!(
                "test[{}]: {:?}, expected {}, actual {}",
                i,
                d,
                d.result.is_ok(),
                result.is_ok()
            );

            assert_eq!(result.is_ok(), d.result.is_ok(), "{}", msg);

            if d.result.is_ok() {
                let test_result_val = *d.result.as_ref().ok().unwrap();
                let result_val = result.ok().unwrap();

                msg = format!(
                    "test[{}]: {:?}, expected {}, actual {}",
                    i, d, test_result_val, result_val
                );

                assert_eq!(test_result_val, result_val, "{}", msg);
            }
        }
    }

    #[test]
    fn test_envd_cgroup_memory_limit_calculation() {
        let meminfo = "MemTotal:        2097152 kB\nMemFree:         1024000 kB\n";
        let total = parse_memtotal_bytes(meminfo).unwrap();
        assert_eq!(total, 2 * 1024 * 1024 * 1024);
        assert_eq!(
            envd_cgroup_memory_limit_bytes(total),
            Some(2 * 1024 * 1024 * 1024 - 128 * 1024 * 1024)
        );

        let small = 512 * 1024 * 1024;
        assert_eq!(
            envd_cgroup_memory_limit_bytes(small),
            Some(small - small / 8)
        );
        assert_eq!(parse_memtotal_bytes("MemFree: 100 kB\n"), None);
    }

    #[test]
    fn test_raise_envd_cgroup_memory_limits_in_dir() {
        let logger = slog::Logger::root(slog::Discard, o!());
        let dir = tempdir().unwrap();
        let user_dir = dir.path().join("user");
        let ptys_dir = dir.path().join("ptys");
        fs::create_dir(&user_dir).unwrap();
        fs::create_dir(&ptys_dir).unwrap();

        fs::write(user_dir.join("memory.max"), "900000000\n").unwrap();
        fs::write(user_dir.join("memory.high"), "900000000\n").unwrap();
        fs::write(ptys_dir.join("memory.max"), "max\n").unwrap();
        fs::write(ptys_dir.join("memory.high"), "3000000000\n").unwrap();

        let target = 1_900_000_000u64;
        raise_envd_cgroup_memory_limits_in_dir(&logger, dir.path(), target);

        assert_eq!(
            fs::read_to_string(user_dir.join("memory.max")).unwrap(),
            target.to_string()
        );
        assert_eq!(
            fs::read_to_string(user_dir.join("memory.high")).unwrap(),
            target.to_string()
        );
        // "max" and already-larger limits are preserved untouched.
        assert_eq!(
            fs::read_to_string(ptys_dir.join("memory.max")).unwrap(),
            "max\n"
        );
        assert_eq!(
            fs::read_to_string(ptys_dir.join("memory.high")).unwrap(),
            "3000000000\n"
        );
    }

    #[test]
    fn test_parse_cpu_list_count() {
        assert_eq!(parse_cpu_list_count("0\n"), Some(1));
        assert_eq!(parse_cpu_list_count("0-3\n"), Some(4));
        assert_eq!(parse_cpu_list_count("0-1,3,5-6"), Some(5));
        assert_eq!(parse_cpu_list_count("0,2,4"), Some(3));
        assert_eq!(parse_cpu_list_count(""), None);
        assert_eq!(parse_cpu_list_count("   "), None);
        assert_eq!(parse_cpu_list_count("3-1"), None);
        assert_eq!(parse_cpu_list_count("0,,2"), None);
        assert_eq!(parse_cpu_list_count("abc"), None);
    }

    #[test]
    fn test_read_online_memory_bytes_from() {
        let dir = tempdir().unwrap();
        let block_size = 128 * 1024 * 1024u64; // 0x8000000
        fs::write(dir.path().join("block_size_bytes"), "8000000\n").unwrap();
        for idx in 0..8 {
            let block = dir.path().join(format!("memory{}", idx));
            fs::create_dir(&block).unwrap();
            fs::write(block.join("online"), "1\n").unwrap();
        }
        // Offline block should not be counted.
        let offline = dir.path().join("memory8");
        fs::create_dir(&offline).unwrap();
        fs::write(offline.join("online"), "0\n").unwrap();
        // Non-numeric memory* entries should be ignored.
        let ignored = dir.path().join("memory_probe");
        fs::create_dir(&ignored).unwrap();
        fs::write(ignored.join("online"), "1\n").unwrap();

        assert_eq!(
            read_online_memory_bytes_from(dir.path().to_str().unwrap()),
            Some(8 * block_size)
        );
    }

    #[tokio::test]
    async fn test_online_cpus_handles_guest_auto_online_and_delayed_acpi() {
        // Case 1: guest/udev already auto-onlined all added vCPUs before RPC arrived.
        let mut writes = 0u32;
        let sleeps = std::cell::Cell::new(0u32);
        let res = online_cpus_to_target(
            4,
            2,
            |_| {
                writes += 1;
                Ok(0)
            },
            || Some(4),
            || {
                sleeps.set(sleeps.get() + 1);
                async {}
            },
            10,
        )
        .await
        .unwrap();
        assert_eq!(res, 4);
        assert_eq!(writes, 0);
        assert_eq!(sleeps.get(), 0);

        // Case 2: guest auto-onlined 1 of 2 added vCPUs (online=3), agent onlines the 4th.
        let online = std::cell::Cell::new(3u32);
        let mut requested_missing = Vec::new();
        let sleeps2 = std::cell::Cell::new(0u32);
        let res2 = online_cpus_to_target(
            4,
            2,
            |missing| {
                requested_missing.push(missing);
                online.set(4);
                Ok(1)
            },
            || Some(online.get()),
            || {
                sleeps2.set(sleeps2.get() + 1);
                async {}
            },
            10,
        )
        .await
        .unwrap();
        assert_eq!(res2, 4);
        assert_eq!(requested_missing, vec![1]);
        assert_eq!(sleeps2.get(), 0);

        // Case 3: ACPI hotplug arrives after 3 retries.
        let pass = std::cell::Cell::new(0u32);
        let online3 = std::cell::Cell::new(2u32);
        let sleeps3 = std::cell::Cell::new(0u32);
        let res3 = online_cpus_to_target(
            4,
            2,
            |_| {
                let p = pass.get();
                pass.set(p + 1);
                if p == 2 {
                    online3.set(4);
                    Ok(2)
                } else {
                    Ok(0)
                }
            },
            || Some(online3.get()),
            || {
                sleeps3.set(sleeps3.get() + 1);
                async {}
            },
            10,
        )
        .await
        .unwrap();
        assert_eq!(res3, 4);
        assert_eq!(sleeps3.get(), 2);

        // Case 4: timeout when target vCPU count is never reached.
        let sleeps4 = std::cell::Cell::new(0u32);
        assert!(online_cpus_to_target(
            4,
            2,
            |_| Ok(0),
            || Some(2),
            || {
                sleeps4.set(sleeps4.get() + 1);
                async {}
            },
            3,
        )
        .await
        .is_err());
        assert_eq!(sleeps4.get(), 2);

        // Case 5: legacy shim fallback counts incremental writes.
        let sleeps5 = std::cell::Cell::new(0u32);
        let res5 = online_cpus_delta(
            2,
            |_| Ok(1),
            || {
                sleeps5.set(sleeps5.get() + 1);
                async {}
            },
            5,
        )
        .await
        .unwrap();
        assert_eq!(res5, 2);
        assert_eq!(sleeps5.get(), 1);
    }

    #[tokio::test]
    async fn test_online_memory_target_driven_and_legacy_fallback() {
        let gib = 1024 * 1024 * 1024u64;

        // Case 1 (target-driven): kernel already auto-onlined all DIMMs before RPC -> 0 sleeps.
        let mut writes = 0u32;
        let sleeps = std::cell::Cell::new(0u32);
        online_memory_to_target(
            2 * gib,
            || {
                writes += 1;
                Ok(0)
            },
            || Some(2 * gib),
            || {
                sleeps.set(sleeps.get() + 1);
                async {}
            },
            10,
        )
        .await
        .unwrap();
        assert_eq!(writes, 0);
        assert_eq!(sleeps.get(), 0);

        // Case 2 (target-driven): ACPI DIMM delayed 5 passes (> 50ms) -> must NOT exit early.
        let step = std::cell::Cell::new(0usize);
        let online_bytes = std::cell::Cell::new(gib);
        let sleeps2 = std::cell::Cell::new(0u32);
        online_memory_to_target(
            2 * gib,
            || {
                let p = step.get();
                step.set(p + 1);
                if p == 4 {
                    online_bytes.set(gib + 512 * 1024 * 1024);
                    Ok(4)
                } else if p == 6 {
                    online_bytes.set(2 * gib);
                    Ok(4)
                } else {
                    Ok(0)
                }
            },
            || Some(online_bytes.get()),
            || {
                sleeps2.set(sleeps2.get() + 1);
                async {}
            },
            20,
        )
        .await
        .unwrap();
        assert_eq!(step.get(), 7);
        assert_eq!(sleeps2.get(), 6);

        // Case 3 (target-driven): target never reached returns Err so create fails explicitly.
        let sleeps3 = std::cell::Cell::new(0u32);
        assert!(online_memory_to_target(
            2 * gib,
            || Ok(0),
            || Some(gib),
            || {
                sleeps3.set(sleeps3.get() + 1);
                async {}
            },
            4,
        )
        .await
        .is_err());
        assert_eq!(sleeps3.get(), 3);

        // Case 4 (legacy fallback, target == 0): delayed ACPI at pass 4 is still caught,
        // then settles after 2 quiet passes post-change.
        let step4 = std::cell::Cell::new(0usize);
        let onlined_seq = [0, 0, 0, 0, 2, 0, 0, 0];
        let mem_seq = [
            gib,
            gib,
            gib,
            gib,
            gib,
            gib + 256,
            2 * gib,
            2 * gib,
            2 * gib,
        ];
        let sleeps4 = std::cell::Cell::new(0u32);
        assert!(online_memory_legacy_settle(
            || {
                let idx = step4.get();
                let v = onlined_seq[idx.min(onlined_seq.len() - 1)];
                step4.set(idx + 1);
                Ok(v)
            },
            || Some(mem_seq[step4.get().min(mem_seq.len() - 1)]),
            || {
                sleeps4.set(sleeps4.get() + 1);
                async {}
            },
            20,
        )
        .await
        .unwrap());
        assert_eq!(step4.get(), 8);
        assert_eq!(sleeps4.get(), 7);

        // Case 5 (legacy fallback, target == 0): no change ever observed waits
        // MEMORY_SETTLE_QUIET_PASSES_BEFORE_CHANGE passes rather than exiting after 1 sleep.
        let sleeps5 = std::cell::Cell::new(0u32);
        assert!(online_memory_legacy_settle(
            || Ok(0),
            || Some(2 * gib),
            || {
                sleeps5.set(sleeps5.get() + 1);
                async {}
            },
            20,
        )
        .await
        .unwrap());
        assert_eq!(sleeps5.get(), MEMORY_SETTLE_QUIET_PASSES_BEFORE_CHANGE - 1);
    }
}
