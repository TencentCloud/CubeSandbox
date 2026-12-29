// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// CubeShim extension ttrpc daemon service.
//
// The containerd shim framework only registers the Task service on its socket,
// so extensions run as a companion ttrpc daemon (`ShimExtDaemon`) owned by
// `Service` (`srv.rs`) on the exact same Tokio runtime as the containerd Task
// server. Tying `ShimExtDaemon` to `Service` keeps the `ttrpc::r#async::Server`
// (and its connection-shutdown channels) alive until `ExitSignal` fires, and
// shuts it down cleanly alongside the Task server.
//
// The service definition is owned by CubeShim in `protoc/protos/shim_ext.proto`;
// Cubelet generates its client from it.

use std::fs::{self, Permissions};
use std::io;
use std::os::unix::fs::{FileTypeExt, PermissionsExt};
use std::os::unix::io::{AsRawFd, IntoRawFd};
use std::os::unix::net::{UnixListener as StdUnixListener, UnixStream as StdUnixStream};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use crate::common::utils::Utils;
use crate::hypervisor::cube_hypervisor as CH;
use crate::service::update_ext::strip_file_url;
use async_trait::async_trait;
use protoc::shim_ext::{
    HotplugVirtioFsRequest, HotplugVirtioFsResponse, PauseSnapshotResumeRequest,
    PauseSnapshotResumeResponse, SnapshotPauseRequest, SnapshotPauseResponse, SnapshotRenewRequest,
    SnapshotRenewResponse, SnapshotRequest, SnapshotResponse, SnapshotResumeRequest,
    SnapshotResumeResponse,
};
use protoc::shim_ext_ttrpc::{create_shim_ext_service, ShimExtService};
use tokio::sync::Mutex;
use ttrpc::r#async::{Server, TtrpcContext};

use crate::log::Log;
use crate::sandbox::sb::{
    fork_snapshot_resume_action_state, release_unstarted_fork_snapshot, renew_fork_snapshot,
    ForkSnapshotResumeAction, ForkSnapshotState, SandBox,
};
use crate::{errf, infof, warnf};
use cube_hypervisor::SnapshotType;

/// How long an early SnapshotResume waits for the Snapshot RPC to start before
/// treating the pause as abandoned (e.g. Cubelet never got the SnapshotPause
/// reply and is rolling back).
const SNAPSHOT_RESUME_AWAIT_TIMEOUT: Duration = Duration::from_secs(10);

/// Filesystem socket path for a sandbox's extension service, next to the
/// cloud-hypervisor socket in `/run/vc/vm/<sandbox id>/shim-ext.sock`.
pub fn socket_path(sandbox_id: &str) -> Result<PathBuf, String> {
    let id = sandbox_id.trim();
    if id.is_empty() || id.contains('/') || id == "." || id == ".." {
        return Err(format!(
            "invalid sandbox id for shim ext socket: {:?}",
            sandbox_id
        ));
    }
    Ok(Utils::shim_ext_socket_path(id))
}

/// Canonical `unix://` ttrpc address for a sandbox's extension service.
pub fn socket_addr(sandbox_id: &str) -> Result<String, String> {
    Ok(format!("unix://{}", socket_path(sandbox_id)?.display()))
}

/// Remove a stale extension socket file if one exists for `sandbox_id`.
/// Safe to call from `shim delete` after an unclean shim exit.
pub fn remove_socket_for_sandbox(sandbox_id: &str) {
    if let Ok(path) = socket_path(sandbox_id) {
        remove_socket_file(&path);
    }
}

fn remove_socket_file(path: &Path) {
    if let Ok(md) = fs::symlink_metadata(path) {
        if md.file_type().is_socket() {
            let _ = fs::remove_file(path);
        }
    }
}

fn bind_unix_listener(path: &Path) -> Result<StdUnixListener, String> {
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)
            .map_err(|e| format!("create socket parent {} failed: {}", parent.display(), e))?;
    }

    let listener = match StdUnixListener::bind(path) {
        Ok(l) => l,
        Err(e) if e.kind() == io::ErrorKind::AddrInUse => {
            // Never unlink a socket owned by a live shim.
            if StdUnixStream::connect(path).is_ok() {
                return Err(format!(
                    "shim ext socket {} is already in use by a live listener",
                    path.display()
                ));
            }
            remove_socket_file(path);
            StdUnixListener::bind(path).map_err(|e| {
                format!(
                    "bind {} after removing stale socket failed: {}",
                    path.display(),
                    e
                )
            })?
        }
        Err(e) => return Err(format!("bind {} failed: {}", path.display(), e)),
    };

    fs::set_permissions(path, Permissions::from_mode(0o600))
        .map_err(|e| format!("chmod 0600 {} failed: {}", path.display(), e))?;
    Ok(listener)
}

#[derive(Clone)]
pub struct ShimExt {
    sandbox: Arc<Mutex<SandBox>>,
    lifecycle_lock: Arc<Mutex<()>>,
    fork_snapshot: Arc<Mutex<ForkSnapshotState>>,
    fork_snapshot_tick: tokio::sync::watch::Sender<u64>,
    log: Log,
}

impl ShimExt {
    pub(crate) fn new(
        sandbox: Arc<Mutex<SandBox>>,
        lifecycle_lock: Arc<Mutex<()>>,
        log: Log,
        fork_snapshot: Arc<Mutex<ForkSnapshotState>>,
        fork_snapshot_tick: tokio::sync::watch::Sender<u64>,
    ) -> Self {
        Self {
            sandbox,
            lifecycle_lock,
            fork_snapshot,
            fork_snapshot_tick,
            log,
        }
    }
}

#[async_trait]
impl ShimExtService for ShimExt {
    async fn hotplug_virtio_fs(
        &self,
        _ctx: &TtrpcContext,
        req: HotplugVirtioFsRequest,
    ) -> ttrpc::Result<HotplugVirtioFsResponse> {
        infof!(
            self.log,
            "hotplug virtiofs tag:{} dir:{} container:{} mount:{} ro:{} xattr:{} threads:{} cache:{} wb:{} no_rdp:{}",
            req.tag,
            req.shared_dir,
            req.container_id,
            req.mount_path,
            req.read_only,
            req.xattr,
            req.thread_pool_size,
            req.cache,
            req.writeback,
            req.no_readdirplus
        );
        let _lifecycle = self.lifecycle_lock.lock().await;
        match SandBox::hotplug_virtiofs(&self.sandbox, &req).await {
            Ok(guest_mount_point) => Ok(HotplugVirtioFsResponse {
                guest_mount_point,
                ..Default::default()
            }),
            Err(e) => {
                errf!(self.log, "hotplug virtiofs failed:{}", e);
                Err(ttrpc::Error::Others(e))
            }
        }
    }

    async fn snapshot_pause(
        &self,
        _ctx: &TtrpcContext,
        req: SnapshotPauseRequest,
    ) -> ttrpc::Result<SnapshotPauseResponse> {
        infof!(self.log, "snapshot pause snapshot_id:{}", req.snapshot_id);
        let _lifecycle = self.lifecycle_lock.lock().await;
        let mut sb = self.sandbox.lock().await;
        sb.fork_snapshot_pause(&req.snapshot_id)
            .await
            .map_err(|e| {
                errf!(self.log, "snapshot pause failed:{}", e);
                ttrpc::Error::Others(e)
            })?;
        Ok(SnapshotPauseResponse::default())
    }

    async fn snapshot(
        &self,
        _ctx: &TtrpcContext,
        req: SnapshotRequest,
    ) -> ttrpc::Result<SnapshotResponse> {
        infof!(
            self.log,
            "snapshot snapshot_id:{} destination:{} memory_vol:{} type:{}",
            req.snapshot_id,
            req.destination_url,
            req.memory_vol_url,
            req.snapshot_type
        );
        let snapshot_id = req.snapshot_id.clone();
        let destination = strip_file_url(&req.destination_url);
        if snapshot_id.is_empty() || destination.is_empty() {
            return Err(ttrpc::Error::Others(
                "snapshot id and destination are required".to_string(),
            ));
        }
        let memory_vol_url = {
            let trimmed = req.memory_vol_url.trim();
            if trimmed.is_empty() {
                None
            } else {
                Some(trimmed.to_string())
            }
        };
        let snapshot_type = match req.snapshot_type.trim() {
            "" => SnapshotType::Full,
            raw => raw.parse::<SnapshotType>().map_err(|e| {
                errf!(self.log, "snapshot invalid snapshot_type: {}", e);
                ttrpc::Error::Others(e)
            })?,
        };

        // Phase 1: issue the fork (VmSnapshot) under the lifecycle lock.
        // An early SnapshotResume waits on the transaction state tick (see
        // snapshot_resume below) and does not hold this lock, so it cannot
        // overtake or block pause -> serialize -> fork. The lock is released
        // before waiting for the terminal VMM event.
        let rx = {
            let _lifecycle = self.lifecycle_lock.lock().await;
            let mut sb = self.sandbox.lock().await;
            match sb
                .fork_snapshot_begin(&snapshot_id, &destination, memory_vol_url, snapshot_type)
                .await
            {
                Ok(Some(rx)) => rx,
                Ok(None) => {
                    // VmFork refused the VM; the shim completed an inline
                    // snapshot while paused. SnapshotResume still releases the
                    // guest hold.
                    infof!(
                        self.log,
                        "snapshot finished via inline fallback snapshot_id:{}",
                        snapshot_id
                    );
                    return Ok(SnapshotResponse {
                        written_bytes: 0,
                        ..Default::default()
                    });
                }
                Err(e) => {
                    sb.fork_snapshot_begin_failed(&snapshot_id).await;
                    errf!(self.log, "snapshot fork begin failed:{}", e);
                    return Err(ttrpc::Error::Others(e));
                }
            }
        };

        // Phase 2: wait for SnapshotComplete/SnapshotFail without holding any
        // shim lock, so SnapshotResume can resume the VM while the child dumps.
        let wait_result = CH::CubeHypervisor::wait_snapshot_complete(rx).await;
        if let Err(e) = &wait_result {
            errf!(self.log, "snapshot wait failed:{}", e);
        }

        // Phase 3: transition out of Dumping and persist metadata on success.
        let _lifecycle = self.lifecycle_lock.lock().await;
        let mut sb = self.sandbox.lock().await;
        let written_bytes = sb
            .fork_snapshot_finish(&snapshot_id, &destination, wait_result)
            .await
            .map_err(|e| {
                errf!(self.log, "snapshot finish failed:{}", e);
                ttrpc::Error::Others(e)
            })?;
        infof!(
            self.log,
            "snapshot finished snapshot_id:{} written_bytes:{}",
            snapshot_id,
            written_bytes
        );
        Ok(SnapshotResponse {
            written_bytes,
            ..Default::default()
        })
    }

    async fn snapshot_resume(
        &self,
        _ctx: &TtrpcContext,
        req: SnapshotResumeRequest,
    ) -> ttrpc::Result<SnapshotResumeResponse> {
        infof!(self.log, "snapshot resume snapshot_id:{}", req.snapshot_id);
        // An early SnapshotResume may arrive after SnapshotPause but before
        // the Snapshot RPC has issued VmSnapshot. Wait for the transaction to
        // become resumable without holding lifecycle_lock, so the Snapshot
        // RPC can still acquire it and start; once it starts (or fails), the
        // tick wakes us and we resume under the normal serialized path.
        let mut tick = self.fork_snapshot_tick.subscribe();
        loop {
            let action =
                fork_snapshot_resume_action_state(&self.fork_snapshot, &req.snapshot_id).await;
            match action {
                Ok(ForkSnapshotResumeAction::Ready) => break,
                Ok(ForkSnapshotResumeAction::Done) => return Ok(SnapshotResumeResponse::default()),
                Ok(ForkSnapshotResumeAction::Wait) => {
                    match tokio::time::timeout(SNAPSHOT_RESUME_AWAIT_TIMEOUT, tick.changed()).await
                    {
                        Ok(Ok(())) => {}
                        Ok(Err(_)) => {
                            return Err(ttrpc::Error::Others(
                                "snapshot state watcher closed".to_string(),
                            ));
                        }
                        Err(_) => {
                            // The pause was never followed by a Snapshot RPC
                            // (e.g. Cubelet's SnapshotPause reply was lost):
                            // release the hold so this resume can proceed.
                            release_unstarted_fork_snapshot(
                                &self.fork_snapshot,
                                &self.fork_snapshot_tick,
                                &req.snapshot_id,
                            )
                            .await;
                        }
                    }
                }
                Err(e) => {
                    errf!(self.log, "snapshot resume failed:{}", e);
                    return Err(ttrpc::Error::Others(e));
                }
            }
        }
        let _lifecycle = self.lifecycle_lock.lock().await;
        let mut sb = self.sandbox.lock().await;
        sb.fork_snapshot_resume(&req.snapshot_id)
            .await
            .map_err(|e| {
                errf!(self.log, "snapshot resume failed:{}", e);
                ttrpc::Error::Others(e)
            })?;
        Ok(SnapshotResumeResponse::default())
    }

    async fn snapshot_renew(
        &self,
        _ctx: &TtrpcContext,
        req: SnapshotRenewRequest,
    ) -> ttrpc::Result<SnapshotRenewResponse> {
        // Only the fork state deadline is updated: do not take lifecycle_lock
        // or the sandbox lock, which Phase 1 of Snapshot holds across
        // pause -> serialize -> fork.
        renew_fork_snapshot(&self.fork_snapshot, &req.snapshot_id)
            .await
            .map_err(|e| {
                errf!(self.log, "snapshot renew failed:{}", e);
                ttrpc::Error::Others(e)
            })?;
        Ok(SnapshotRenewResponse::default())
    }

    async fn pause_snapshot_resume(
        &self,
        _ctx: &TtrpcContext,
        _req: PauseSnapshotResumeRequest,
    ) -> ttrpc::Result<PauseSnapshotResumeResponse> {
        infof!(self.log, "pause snapshot resume");
        let _lifecycle = self.lifecycle_lock.lock().await;
        let mut sb = self.sandbox.lock().await;
        sb.resume_pause_snapshot_keep_vm().await.map_err(|e| {
            errf!(self.log, "pause snapshot resume failed:{}", e);
            ttrpc::Error::Others(e)
        })?;
        Ok(PauseSnapshotResumeResponse::default())
    }
}

/// Companion ttrpc daemon sharing the shim process's Tokio runtime.
///
/// Must be held by `Service` until the shim exits: `ttrpc::r#async::Server`
/// owns the connection-shutdown watch sender, so dropping `Server` immediately
/// terminates accepted client connections even while the accept task is alive.
pub struct ShimExtDaemon {
    path: PathBuf,
    server: Server,
    log: Log,
}

impl ShimExtDaemon {
    pub async fn start(
        sandbox_id: &str,
        sandbox: Arc<Mutex<SandBox>>,
        lifecycle_lock: Arc<Mutex<()>>,
        log: Log,
    ) -> Self {
        let path = match socket_path(sandbox_id) {
            Ok(path) => path,
            Err(e) => {
                errf!(log, "start shim ext daemon failed:{}", e);
                std::process::exit(1);
            }
        };
        match Self::start_at_path(path, sandbox, lifecycle_lock, log.clone()).await {
            Ok(daemon) => daemon,
            Err(e) => {
                errf!(log, "start shim ext daemon failed:{}", e);
                std::process::exit(1);
            }
        }
    }

    pub async fn start_at_path(
        path: PathBuf,
        sandbox: Arc<Mutex<SandBox>>,
        lifecycle_lock: Arc<Mutex<()>>,
        log: Log,
    ) -> Result<Self, String> {
        let listener = bind_unix_listener(&path)?;
        let raw_fd = listener.into_raw_fd();
        let (fork_snapshot, fork_snapshot_tick) = {
            let sb = sandbox.lock().await;
            (sb.fork_snapshot_handle(), sb.fork_snapshot_tick_handle())
        };

        let ext = Arc::new(Box::new(ShimExt::new(
            sandbox,
            lifecycle_lock,
            log.clone(),
            fork_snapshot,
            fork_snapshot_tick,
        )) as Box<dyn ShimExtService + Send + Sync>);
        let mut server = match Server::new().add_listener(raw_fd) {
            Ok(s) => s
                .set_domain_unix()
                .register_service(create_shim_ext_service(ext)),
            Err(e) => {
                let _ = nix::unistd::close(raw_fd);
                remove_socket_file(&path);
                return Err(format!("add listener {} failed: {}", path.display(), e));
            }
        };

        if let Err(e) = server.start().await {
            let _ = nix::unistd::close(server.as_raw_fd());
            remove_socket_file(&path);
            return Err(format!(
                "start shim ext daemon on {} failed: {}",
                path.display(),
                e
            ));
        }

        infof!(
            log,
            "shim ext daemon listening on unix://{}",
            path.display()
        );
        Ok(Self { path, server, log })
    }

    pub async fn shutdown(mut self) {
        infof!(
            self.log,
            "shutting down shim ext daemon on unix://{}",
            self.path.display()
        );
        if let Err(e) = self.server.shutdown().await {
            warnf!(self.log, "shim ext daemon shutdown warning:{}", e);
        }
        // ttrpc 0.5's stop_listen dups the listener fd into self.listeners[0]
        // without closing it in Drop; close it explicitly before unlinking.
        let _ = nix::unistd::close(self.server.as_raw_fd());
        remove_socket_file(&self.path);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::log::LogLevel;
    use protoc::shim_ext_ttrpc::ShimExtServiceClient;
    use tokio::sync::mpsc::channel;
    use ttrpc::context;

    fn connect_client(path: &Path) -> ShimExtServiceClient {
        let stream = StdUnixStream::connect(path).expect("connect shim ext unix socket");
        let conn = ttrpc::r#async::Client::new(stream.into_raw_fd());
        ShimExtServiceClient::new(conn)
    }

    #[tokio::test]
    async fn daemon_stays_alive_on_shared_tokio_runtime_until_shutdown() {
        let dir = std::env::temp_dir().join(format!("cube-shim-ext-ut-{}", uuid::Uuid::new_v4()));
        fs::create_dir_all(&dir).expect("create test dir");
        let sock = dir.join("cube-shim-ext-test.sock");
        let log = Log::new("ext-test".to_string(), "Shim".to_string(), LogLevel::Info);
        let (tx, _rx) = channel(8);
        let sb = Arc::new(Mutex::new(SandBox::new(
            "ext-test".to_string(),
            log.clone(),
            false,
            tx,
        )));

        let daemon =
            ShimExtDaemon::start_at_path(sock.clone(), sb.clone(), Arc::new(Mutex::new(())), log)
                .await
                .expect("start shim ext daemon");

        // Yield so any premature Server drop bug would have already fired.
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;

        // Serve multiple sequential connections & requests on the shared runtime.
        for tag in ["bad/tag", ""] {
            let client = connect_client(&sock);
            let req = HotplugVirtioFsRequest {
                tag: tag.to_string(),
                shared_dir: "/tmp".to_string(),
                mount_path: "/mnt/test".to_string(),
                ..Default::default()
            };
            let err = client
                .hotplug_virtio_fs(context::with_timeout(5_000_000_000), &req)
                .await
                .expect_err("invalid tag should return application error, not BrokenPipe");
            let msg = format!("{err:?}");
            assert!(
                msg.contains("invalid virtiofs tag"),
                "expected handler error from live daemon, got: {msg}"
            );
        }

        daemon.shutdown().await;
        assert!(!sock.exists(), "socket file should be removed on shutdown");
        assert!(StdUnixStream::connect(&sock).is_err());
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn snapshot_rejects_unknown_snapshot_type() {
        let dir = std::env::temp_dir().join(format!("cube-shim-ext-type-{}", uuid::Uuid::new_v4()));
        fs::create_dir_all(&dir).expect("create test dir");
        let sock = dir.join("cube-shim-ext-type.sock");
        let log = Log::new("ext-type".to_string(), "Shim".to_string(), LogLevel::Info);
        let (tx, _rx) = channel(8);
        let sb = Arc::new(Mutex::new(SandBox::new(
            "ext-type".to_string(),
            log.clone(),
            false,
            tx,
        )));
        let daemon = ShimExtDaemon::start_at_path(sock.clone(), sb, Arc::new(Mutex::new(())), log)
            .await
            .expect("start shim ext daemon");
        let client = connect_client(&sock);
        let req = SnapshotRequest {
            snapshot_id: "snap-1".to_string(),
            destination_url: "/tmp/cube-test-snap".to_string(),
            snapshot_type: "bogus".to_string(),
            ..Default::default()
        };
        let err = client
            .snapshot(context::with_timeout(5_000_000_000), &req)
            .await
            .expect_err("unknown snapshot type must be rejected");
        assert!(
            format!("{err:?}").contains("Invalid snapshot type"),
            "unexpected error: {err:?}"
        );
        daemon.shutdown().await;
        let _ = fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn hotplug_serialization_does_not_hold_sandbox_lock() {
        let dir = std::env::temp_dir().join(format!("cube-shim-ext-lock-{}", uuid::Uuid::new_v4()));
        fs::create_dir_all(&dir).expect("create test dir");
        let sock = dir.join("cube-shim-ext-lock.sock");
        let log = Log::new("ext-lock".to_string(), "Shim".to_string(), LogLevel::Info);
        let (tx, _rx) = channel(8);
        let sb = Arc::new(Mutex::new(SandBox::new(
            "ext-lock".to_string(),
            log.clone(),
            false,
            tx,
        )));
        let lifecycle_lock = Arc::new(Mutex::new(()));

        let daemon =
            ShimExtDaemon::start_at_path(sock.clone(), sb.clone(), lifecycle_lock.clone(), log)
                .await
                .expect("start shim ext daemon");

        // Hold `lifecycle_lock` (simulating an in-flight snapshot/pause or
        // another hotplug RPC waiting on guest mount).
        let held_lifecycle = lifecycle_lock.lock().await;
        let sock_for_call = sock.clone();
        let inflight = tokio::spawn(async move {
            let client = connect_client(&sock_for_call);
            let req = HotplugVirtioFsRequest {
                tag: "vol1".to_string(),
                shared_dir: "/tmp".to_string(),
                mount_path: "/mnt/vol1".to_string(),
                ..Default::default()
            };
            client
                .hotplug_virtio_fs(context::with_timeout(5_000_000_000), &req)
                .await
        });

        tokio::time::sleep(std::time::Duration::from_millis(30)).await;
        assert!(
            !inflight.is_finished(),
            "hotplug should wait on lifecycle_lock"
        );
        // `sandbox` lock must remain free for read/exec Task RPCs (`state`,
        // `stats`, `pids`, `exec`, `wait`) while `lifecycle_lock` is held.
        assert!(
            sb.try_lock().is_ok(),
            "sandbox lock must not be blocked while waiting on lifecycle_lock"
        );

        drop(held_lifecycle);
        let err = inflight.await.unwrap().expect_err("uninitialized sandbox");
        assert!(format!("{err:?}").contains("sandbox not running"));

        daemon.shutdown().await;
        let _ = fs::remove_dir_all(&dir);
    }
}
