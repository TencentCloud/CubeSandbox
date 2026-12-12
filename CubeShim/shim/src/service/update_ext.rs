// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use crate::capabilities;
use crate::log::Log;
use crate::sandbox::snapshot_mode::SnapshotMode;
use crate::telemetry::{self, Trace};
use crate::{common::CResult, errf, infof, sandbox::sb::SandBox};
use cube_hypervisor::config::RestoreConfig;
use cube_hypervisor::SnapshotType;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::path::{Path, PathBuf};

// ── annotation keys ──────────────────────────────────────────────────────────

/// Identifies the update action to perform.
///
/// Supported values are the actions in [`capabilities::UPDATE_ACTIONS`].
const ANNO_UPDATE_EXT_ACTION: &str = "cube.shimapi.update.action";
const ANNO_SNAPSHOT_CAPTURE_CONFIG: &str = "cube.shimapi.update.snapshot.capture_config";
const ANNO_SNAPSHOT_ID: &str = "cube.shimapi.update.snapshot.id";

/// (RollbackSnapshot) **Required.** JSON-encoded `RollbackRestoreConfig`,
/// aligned with hypervisor `RestoreConfig`.
///
/// Required fields:
///   `source_url`  — URL of the snapshot to restore from (e.g. `file:///data/snapshots/foo`)
///
/// Optional fields (replace backend devices after restore):
///   `disks`, `net`, `fs`, `vsock`, `pmem`, `prefault`, `dirty_log`, `memory_vol_url`
const ANNO_ROLLBACK_RESTORE_CONFIG: &str = "cube.shimapi.update.rollback.restore_config";

/// (PauseToSnapshot) **Required.** JSON-encoded `PauseSnapshotConfig`.
/// Cubelet prepares the CubeCow destination / memory volume and passes them
/// here so pause shares the CommitSandbox catalog layout (no hardcoded
/// `/data/cubelet/root/pausevm/<id>` bypass).
const ANNO_PAUSE_SNAPSHOT_CONFIG: &str = "cube.shimapi.update.pause.snapshot_config";

// ── restore config aligned with hypervisor RestoreConfig ─────────────────────

/// Wire format for RollbackSnapshot, directly mirrors `RestoreConfig` in
/// hypervisor/vmm/src/config.rs so callers work with a single familiar struct.
#[derive(Debug, Serialize, Deserialize)]
struct RollbackRestoreConfig {
    /// URL of the snapshot to restore from (e.g. `file:///data/snapshots/foo`).
    pub source_url: String,

    /// Replace block devices after restore.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub disks: Option<Vec<cube_hypervisor::vm_config::DiskConfig>>,

    /// Replace network interfaces after restore.
    ///
    /// Optional in practice: when omitted, the shim overrides the restored
    /// VM's net devices with the sandbox's CURRENT net config
    /// ([`SandBox::net_restore_override`]). A snapshot pins the TAP name the
    /// sandbox owned when it was taken; after an intervening pause/resume
    /// that TAP may belong to another sandbox, and restoring it by name
    /// fails with EBUSY. An explicit `net` here still wins.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub net: Option<Vec<cube_hypervisor::vm_config::NetConfig>>,

    /// Replace virtio-fs mounts after restore.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub fs: Option<Vec<cube_hypervisor::vm_config::FsConfig>>,

    /// Replace vsock device after restore.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub vsock: Option<cube_hypervisor::vm_config::VsockConfig>,

    /// Replace pmem devices after restore.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pmem: Option<Vec<cube_hypervisor::vm_config::PmemConfig>>,

    /// Prefault memory pages on restore (default: false).
    #[serde(default)]
    pub prefault: bool,

    /// Enable dirty log after restore (default: false).
    #[serde(default)]
    pub dirty_log: bool,

    /// Optional URL for reading memory range data from a separate volume.
    /// Mirrors RestoreConfig.memory_vol_url: when set, memory data is read
    /// from this path instead of source_url/<memory-ranges>.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory_vol_url: Option<String>,
}

impl From<RollbackRestoreConfig> for RestoreConfig {
    fn from(r: RollbackRestoreConfig) -> Self {
        RestoreConfig {
            source_url: PathBuf::from(r.source_url),
            disks: r.disks,
            net: r.net,
            fs: r.fs,
            vsock: r.vsock,
            pmem: r.pmem,
            prefault: r.prefault,
            dirty_log: r.dirty_log,
            memory_vol_url: r.memory_vol_url,
            ivshmem: None,
        }
    }
}

/// Wire format for PauseToSnapshot. Cubelet owns path selection (catalog /
/// CubeCow); the shim only writes the MicroVM snapshot and then exits.
#[derive(Debug, Serialize, Deserialize)]
struct PauseSnapshotConfig {
    /// Host directory (or `file://` URL) for config.json / state.json.
    pub destination_url: String,

    /// Optional CubeCow / device URL for memory ranges. When set, matches the
    /// CommitSandbox layout (`--memory-vol`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory_vol_url: Option<String>,

    /// Same values as cube-runtime `--snapshot-type`: `full`, `sparse-full`,
    /// `incremental`, `soft-dirty`. Missing / empty / unknown defaults to Full
    /// so older Cubelets keep the historical full dump.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub snapshot_type: Option<String>,
}

#[derive(Debug, Deserialize)]
struct FrozenSnapshotConfig {
    snapshot_id: String,
    #[serde(default)]
    destination_url: String,
    memory_vol_url: Option<String>,
    snapshot_type: Option<String>,
    #[serde(default)]
    renew_only: bool,
    /// `full` (default) or `fs-only`. Unknown values are rejected rather than
    /// silently treated as full.
    #[serde(default)]
    snapshot_mode: Option<String>,
    /// Host path of the writable rootfs disk. Required for `fs-only`; used to
    /// find the guest mount point through the sandbox disk map.
    #[serde(default)]
    rootfs_host_path: Option<String>,
}

async fn do_snapshot_capture(
    sb: &mut SandBox,
    annos: &HashMap<String, String>,
    trace: &Trace,
) -> CResult<UpdateOutcome> {
    let raw = annos
        .get(ANNO_SNAPSHOT_CAPTURE_CONFIG)
        .ok_or_else(|| format!("missing annotation: {ANNO_SNAPSHOT_CAPTURE_CONFIG}"))?;
    let config: FrozenSnapshotConfig =
        serde_json::from_str(raw).map_err(|e| format!("invalid snapshot capture config: {e}"))?;
    if config.renew_only {
        sb.renew_snapshot_frozen(&config.snapshot_id).await?;
        return Ok(UpdateOutcome::default());
    }
    let destination = strip_file_url(&config.destination_url);
    let snapshot_type = parse_pause_snapshot_type(config.snapshot_type.as_deref());
    let mode = SnapshotMode::parse(config.snapshot_mode.as_deref())?;
    trace
        .start(telemetry::SPAN_SNAPSHOT_CAPTURE)
        .run(sb.capture_snapshot_frozen(
            &config.snapshot_id,
            &destination,
            config.memory_vol_url,
            snapshot_type,
            mode,
            config.rootfs_host_path.as_deref(),
        ))
        .await?;
    Ok(UpdateOutcome::default())
}

async fn do_snapshot_resume(
    sb: &mut SandBox,
    annos: &HashMap<String, String>,
    trace: &Trace,
) -> CResult<UpdateOutcome> {
    let snapshot_id = annos
        .get(ANNO_SNAPSHOT_ID)
        .ok_or_else(|| format!("missing annotation: {ANNO_SNAPSHOT_ID}"))?;
    trace
        .start(telemetry::SPAN_SNAPSHOT_RESUME)
        .run(sb.resume_snapshot_frozen(snapshot_id))
        .await?;
    Ok(UpdateOutcome::default())
}

fn parse_pause_snapshot_type(raw: Option<&str>) -> SnapshotType {
    let s = raw.map(str::trim).unwrap_or("");
    if s.is_empty() {
        return SnapshotType::Full;
    }
    s.parse().unwrap_or(SnapshotType::Full)
}

/// Outcome of an extended update action.
#[derive(Debug, Default, Clone, Copy)]
pub struct UpdateOutcome {
    /// When true, the shim process should exit after the Update RPC returns
    /// successfully. PauseToSnapshot leaves this false: Cubelet reaps the shim
    /// via task Delete (keep_tombstone) after a clean Update OK, avoiding a
    /// race where self-exit closes ttrpc before the client sees success.
    pub exit_shim: bool,
}

// ── action implementations ────────────────────────────────────────────────────

/// Net override for a rollback restore. The caller's explicit config wins;
/// otherwise the sandbox's current net config is applied so the restored VM
/// binds to the TAP the sandbox owns right now — the snapshot's saved TAP
/// may have been re-leased to another sandbox across a pause/resume, and
/// opening it by name fails with EBUSY.
fn rollback_net_override(
    caller_net: Option<Vec<cube_hypervisor::vm_config::NetConfig>>,
    current_net: Option<Vec<cube_hypervisor::vm_config::NetConfig>>,
) -> Option<Vec<cube_hypervisor::vm_config::NetConfig>> {
    caller_net.or(current_net)
}

/// Roll back the running VM to a previously-taken snapshot.
///
/// Steps:
/// 1. Mark the sandbox paused (a logical state transition, not a VMM-level pause) and
///    disconnect the guest agent, then delete the current VM with `VmDelete`.
/// 2. Restore the target snapshot specified in `restore_config.source_url`, optionally
///    replacing backend devices via the other fields. Restore failure is terminal; the
///    previous VM cannot be restored because no temporary checkpoint is taken.
async fn do_rollback_snapshot(
    sb: &mut SandBox,
    annos: &HashMap<String, String>,
    log: &Log,
    trace: &Trace,
) -> CResult<UpdateOutcome> {
    // --- parse restore_config (required) ---
    let raw = annos
        .get(ANNO_ROLLBACK_RESTORE_CONFIG)
        .ok_or_else(|| format!("missing annotation: {}", ANNO_ROLLBACK_RESTORE_CONFIG))?;

    let rollback_cfg: RollbackRestoreConfig = serde_json::from_str(raw)
        .map_err(|e| format!("invalid {}: {}", ANNO_ROLLBACK_RESTORE_CONFIG, e))?;

    infof!(
        log,
        "rollback snapshot: target source_url={}",
        rollback_cfg.source_url
    );

    let mut restore_config: RestoreConfig = rollback_cfg.into();
    // Resolve net BEFORE teardown: failing here leaves the old VM alive,
    // while a rollback that replays a stale TAP name bricks the sandbox
    // (restore EBUSY after delete_vm, no pause snapshot to resume).
    let caller_net = restore_config.net.take();
    let current_net = if caller_net.is_none() {
        let current = sb.net_restore_override().map_err(|e| {
            errf!(
                log,
                "rollback snapshot: build current net override failed: {}",
                e
            );
            e
        })?;
        if current.is_some() {
            infof!(
                log,
                "rollback snapshot: no caller net override, binding the restored VM to the sandbox's current tap wiring"
            );
        }
        current
    } else {
        None
    };
    restore_config.net = rollback_net_override(caller_net, current_net);

    // --- delegate to sb ---
    sb.rollback_vm(restore_config, trace).await.map_err(|e| {
        errf!(log, "rollback snapshot failed: {}", e);
        e
    })?;

    infof!(log, "rollback snapshot: finished");
    Ok(UpdateOutcome { exit_shim: false })
}

/// Pause the MicroVM into a Cubelet-provided snapshot destination, then ask
/// the task service to exit the shim process.
///
/// Unlike legacy `task.Pause` (hardcoded `/data/cubelet/root/pausevm/<id>`,
/// shim stays alive for in-place Resume), this path:
/// 1. Writes config/state under `destination_url` and optional memory into
///    `memory_vol_url` (CubeCow).
/// 2. Deletes the MicroVM (`pause2snapshot`).
/// 3. Signals shim exit so Resume recreates the sandbox from catalog with the
///    same sandboxID (Cubelet / CubeMaster).
async fn do_pause_to_snapshot(
    sb: &mut SandBox,
    annos: &HashMap<String, String>,
    log: &Log,
    trace: &Trace,
) -> CResult<UpdateOutcome> {
    trace
        .start(telemetry::SPAN_PAUSE_CAPTURE)
        .run(async {
            let raw = annos
                .get(ANNO_PAUSE_SNAPSHOT_CONFIG)
                .ok_or_else(|| format!("missing annotation: {}", ANNO_PAUSE_SNAPSHOT_CONFIG))?;

            let pause_cfg: PauseSnapshotConfig = serde_json::from_str(raw)
                .map_err(|e| format!("invalid {}: {}", ANNO_PAUSE_SNAPSHOT_CONFIG, e))?;

            if pause_cfg.destination_url.trim().is_empty() {
                return Err(format!(
                    "{}: destination_url is required",
                    ANNO_PAUSE_SNAPSHOT_CONFIG
                )
                .into());
            }

            let destination_path = strip_file_url(&pause_cfg.destination_url);
            if destination_path.is_empty() {
                return Err(format!(
                    "{}: destination_url is empty after normalization",
                    ANNO_PAUSE_SNAPSHOT_CONFIG
                )
                .into());
            }
            // Refuse relative paths — Cubelet must pass an absolute host path.
            if !Path::new(&destination_path).is_absolute() {
                return Err(format!(
                    "{}: destination_url must be an absolute path (got {})",
                    ANNO_PAUSE_SNAPSHOT_CONFIG, destination_path
                )
                .into());
            }

            let snapshot_type = parse_pause_snapshot_type(pause_cfg.snapshot_type.as_deref());
            infof!(
                log,
                "pause to snapshot: destination={} memory_vol_url={:?} snapshot_type={}",
                destination_path,
                pause_cfg.memory_vol_url,
                snapshot_type
            );

            sb.pause_vm_to_snapshot(&destination_path, pause_cfg.memory_vol_url, snapshot_type)
                .await
                .map_err(|e| {
                    errf!(log, "pause to snapshot failed: {}", e);
                    e
                })?;

            infof!(
                log,
                "pause to snapshot: finished; wait for Cubelet Delete to reap shim"
            );
            Ok(UpdateOutcome { exit_shim: false })
        })
        .await
}

fn strip_file_url(url: &str) -> String {
    let trimmed = url.trim();
    if let Some(rest) = trimmed.strip_prefix("file://") {
        rest.to_string()
    } else {
        trimmed.to_string()
    }
}

// ── public router ─────────────────────────────────────────────────────────────

pub async fn update_route(
    sb: &mut SandBox,
    annos: &HashMap<String, String>,
    log: &Log,
    trace: &Trace,
) -> CResult<UpdateOutcome> {
    let action = match annos.get(ANNO_UPDATE_EXT_ACTION) {
        Some(a) => a.as_str(),
        None => return Ok(UpdateOutcome::default()), // no extended action requested
    };

    match action {
        capabilities::ACTION_ROLLBACK_SNAPSHOT => do_rollback_snapshot(sb, annos, log, trace).await,
        capabilities::ACTION_PAUSE_TO_SNAPSHOT => do_pause_to_snapshot(sb, annos, log, trace).await,
        capabilities::ACTION_CHECK_PAUSE_ALLOWED => do_check_pause_allowed(sb, log).await,
        capabilities::ACTION_SNAPSHOT_CAPTURE => do_snapshot_capture(sb, annos, trace).await,
        capabilities::ACTION_SNAPSHOT_RESUME => do_snapshot_resume(sb, annos, trace).await,
        // Keep the legacy wording for older Cubelet matchers.
        unknown => Err(capabilities::coded_unknown_action(unknown).into()),
    }
}

/// Cheap Pause preflight: only the open-exec check. Same busy wording as
/// PauseToSnapshot so Cubelet can refuse before cloning the memory volume.
async fn do_check_pause_allowed(sb: &SandBox, log: &Log) -> CResult<UpdateOutcome> {
    if sb.pause_vm_forbidding().await {
        let msg = capabilities::coded_pause_busy();
        errf!(log, "check pause allowed: {}", msg);
        return Err(msg.into());
    }
    Ok(UpdateOutcome { exit_shim: false })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::telemetry::testutil::{
        install, traced_call, INBOUND, INBOUND_PARENT_ID, INBOUND_TRACE_ID, SANDBOX_ID,
    };

    use opentelemetry::trace::Status;
    use protobuf::MessageDyn;
    use tokio::sync::mpsc::channel;

    fn capture_annotations(config: &str) -> HashMap<String, String> {
        let mut annos = HashMap::new();
        annos.insert(ANNO_SNAPSHOT_CAPTURE_CONFIG.to_string(), config.to_string());
        annos
    }

    fn sandbox() -> SandBox {
        let (tx, _rx) = channel::<(String, Box<dyn MessageDyn>)>(8);
        SandBox::new("ut".to_string(), Log::default(), false, tx)
    }

    #[tokio::test(flavor = "current_thread")]
    async fn renew_only_renews_without_opening_a_capture_span() {
        let (exporter, _guard) = install();
        let mut sb = sandbox();
        let trace = Trace::extract(&traced_call(INBOUND), SANDBOX_ID);
        let annos = capture_annotations(
            r#"{"snapshot_id":"snap-1","destination_url":"/data/snap/1","renew_only":true}"#,
        );

        assert!(
            do_snapshot_capture(&mut sb, &annos, &trace).await.is_err(),
            "renewal without a held freeze must fail"
        );
        assert!(
            exporter.finished().is_empty(),
            "renew_only must not open a capture span"
        );
    }

    #[tokio::test(flavor = "current_thread")]
    async fn capture_failure_reports_error_under_the_caller_span() {
        let (exporter, _guard) = install();
        let mut sb = sandbox();
        let trace = Trace::extract(&traced_call(INBOUND), SANDBOX_ID);
        let annos =
            capture_annotations(r#"{"snapshot_id":"snap-1","destination_url":"relative/dir"}"#);

        let err = do_snapshot_capture(&mut sb, &annos, &trace)
            .await
            .expect_err("a relative destination must be rejected");
        assert!(err.to_string().contains("absolute destination"), "{err}");

        let spans = exporter.finished();
        assert_eq!(spans.len(), 1, "one capture span: {spans:?}");
        let span = &spans[0];
        assert_eq!(span.name.as_ref(), telemetry::SPAN_SNAPSHOT_CAPTURE);
        assert_eq!(span.status, Status::error("error"));
        assert_eq!(span.span_context.trace_id().to_string(), INBOUND_TRACE_ID);
        assert_eq!(span.parent_span_id.to_string(), INBOUND_PARENT_ID);
    }

    fn pause_annotations(config: &str) -> HashMap<String, String> {
        let mut annos = HashMap::new();
        annos.insert(ANNO_PAUSE_SNAPSHOT_CONFIG.to_string(), config.to_string());
        annos
    }

    #[tokio::test(flavor = "current_thread")]
    async fn pause_capture_failure_reports_error_under_the_caller_span() {
        let (exporter, _guard) = install();
        let mut sb = sandbox();
        let trace = Trace::extract(&traced_call(INBOUND), SANDBOX_ID);
        let annos = pause_annotations(r#"{"destination_url":"relative/dir"}"#);

        let err = do_pause_to_snapshot(&mut sb, &annos, &Log::default(), &trace)
            .await
            .expect_err("a relative destination must be rejected");
        assert!(err.contains("absolute path"), "{err}");

        let spans = exporter.finished();
        assert_eq!(spans.len(), 1, "one pause capture span: {spans:?}");
        let span = &spans[0];
        assert_eq!(span.name.as_ref(), telemetry::SPAN_PAUSE_CAPTURE);
        assert_eq!(span.status, Status::error("error"));
        assert_eq!(span.span_context.trace_id().to_string(), INBOUND_TRACE_ID);
        assert_eq!(span.parent_span_id.to_string(), INBOUND_PARENT_ID);
    }

    #[tokio::test(flavor = "current_thread")]
    async fn pause_capture_records_nothing_for_an_untraced_caller() {
        let (exporter, _guard) = install();
        let mut sb = sandbox();
        let trace = Trace::extract(&HashMap::new(), SANDBOX_ID);
        let annos = pause_annotations(r#"{"destination_url":"relative/dir"}"#);

        let _ = do_pause_to_snapshot(&mut sb, &annos, &Log::default(), &trace).await;
        assert!(
            exporter.finished().is_empty(),
            "an untraced caller must not record a pause capture span"
        );
    }

    #[test]
    fn strip_file_url_accepts_plain_and_file_scheme() {
        assert_eq!(strip_file_url("file:///data/snap"), "/data/snap");
        assert_eq!(strip_file_url("/data/snap"), "/data/snap");
        assert_eq!(strip_file_url("  /data/snap  "), "/data/snap");
    }

    #[test]
    fn pause_snapshot_config_roundtrip() {
        let raw = r#"{"destination_url":"/data/snap/pause-1","memory_vol_url":"file:///dev/cubecow/mem1"}"#;
        let cfg: PauseSnapshotConfig = serde_json::from_str(raw).unwrap();
        assert_eq!(cfg.destination_url, "/data/snap/pause-1");
        assert_eq!(
            cfg.memory_vol_url.as_deref(),
            Some("file:///dev/cubecow/mem1")
        );
        assert_eq!(cfg.snapshot_type, None);
        assert_eq!(
            parse_pause_snapshot_type(cfg.snapshot_type.as_deref()),
            SnapshotType::Full
        );
    }

    fn net_config(tap: &str) -> Vec<cube_hypervisor::vm_config::NetConfig> {
        vec![cube_hypervisor::vm_config::NetConfig {
            id: Some("net-0".to_string()),
            tap: Some(tap.to_string()),
            ..Default::default()
        }]
    }

    #[test]
    fn rollback_net_override_prefers_the_caller_config() {
        let merged = rollback_net_override(
            Some(net_config("tap-caller")),
            Some(net_config("tap-current")),
        );
        assert_eq!(
            merged.as_ref().map(|n| n[0].tap.as_deref()),
            Some(Some("tap-caller"))
        );
    }

    #[test]
    fn rollback_net_override_fills_the_current_tap_when_the_caller_omits_net() {
        let merged = rollback_net_override(None, Some(net_config("tap-current")));
        assert_eq!(
            merged.as_ref().map(|n| n[0].tap.as_deref()),
            Some(Some("tap-current"))
        );
    }

    #[test]
    fn rollback_net_override_stays_none_when_nothing_overrides() {
        assert!(rollback_net_override(None, None).is_none());
    }

    #[test]
    fn pause_snapshot_config_parses_soft_dirty() {
        let raw = r#"{"destination_url":"/data/snap/pause-1","memory_vol_url":"file:///dev/cubecow/mem1","snapshot_type":"soft-dirty"}"#;
        let cfg: PauseSnapshotConfig = serde_json::from_str(raw).unwrap();
        assert_eq!(cfg.snapshot_type.as_deref(), Some("soft-dirty"));
        assert_eq!(
            parse_pause_snapshot_type(cfg.snapshot_type.as_deref()),
            SnapshotType::SoftDirty
        );
        assert_eq!(
            parse_pause_snapshot_type(Some("sparse-full")),
            SnapshotType::SparseFull
        );
        assert_eq!(
            parse_pause_snapshot_type(Some("incremental")),
            SnapshotType::Incremental
        );
        assert_eq!(parse_pause_snapshot_type(Some("weird")), SnapshotType::Full);
        assert_eq!(parse_pause_snapshot_type(Some("")), SnapshotType::Full);
        assert_eq!(parse_pause_snapshot_type(None), SnapshotType::Full);
    }
}
