// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// S3 (S3LVOL / RCOW) backed implementation of [`crate::engine::Engine`].

use std::collections::HashMap;
use std::io::{ErrorKind, Read, Write};
use std::os::unix::net::UnixStream;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::time::{Duration, Instant};

use chrono::Utc;
use serde::{Deserialize, Serialize};
use tracing::{debug, info, warn};

use crate::config::{AppConfig, S3Config};
use crate::engine::Engine;
use crate::pkg::errors::{CubecowError, CubecowResult};
use crate::pkg::metrics::{
    MetricsCollector, METRIC_SNAPSHOT_COUNT, METRIC_TOTAL_BYTES, METRIC_USED_BYTES,
    METRIC_VOLUME_COUNT,
};
use crate::{Snapshot, Volume, VolumeBlockInfo};

const S3_BLOCK_SIZE: u32 = 512;
const BYTES_PER_GIB: u64 = 1024 * 1024 * 1024;
const TMPCLONE_PREFIX: &str = "__cbc_tmpclone_";
const INDEX_FILE_NAME: &str = "index.json";
const INDEX_TMP_FILE_NAME: &str = "index.json.tmp";

#[derive(Debug, Clone, Serialize, Deserialize)]
struct BdevInfo {
    device_name: String,
    uuid: String,
    nqn: String,
    subsys: u64,
    nsid: u64,
    #[serde(default)]
    device_path: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
enum NameKind {
    Volume {
        size_bytes: u64,
        created_at: String,
        #[serde(default)]
        activated: Option<BdevInfo>,
    },
    Snapshot {
        origin_volume: String,
        size_bytes: u64,
        created_at: String,
        #[serde(default)]
        activated: Option<BdevInfo>,
        /// Persisted `export_uuid` returned by
        /// `rcow_export_snapshot`. Empty until the snapshot is
        /// exported. When non-empty, [`Engine::get_volume_info`]
        /// will call `rcow_get_snapshot_status` to refresh the
        /// upload progress on demand. Kept `#[serde(default)]` so
        /// pre-existing `index.json` files load cleanly.
        #[serde(default)]
        export_uuid: String,
    },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct IndexFile {
    version: u32,
    entries: Vec<IndexEntry>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct IndexEntry {
    name: String,
    #[serde(flatten)]
    kind: NameKind,
}

impl Default for IndexFile {
    fn default() -> Self {
        Self {
            version: 1,
            entries: Vec::new(),
        }
    }
}

/// S3LVOL / RCOW backed engine.
pub struct S3Engine {
    cfg: S3Config,
    rpc: Arc<JsonRpcClient>,
    name_index: RwLock<HashMap<String, NameKind>>,
    metrics: Arc<MetricsCollector>,
}

impl S3Engine {
    /// Initialize the S3 engine from an `AppConfig`.
    pub fn initialize(config: AppConfig) -> anyhow::Result<Self> {
        crate::pkg::logger::init_logging(&config.log)
            .map_err(|e| anyhow::anyhow!("failed to init logging: {e}"))?;
        info!("s3 engine initializing");
        Self::initialize_with_config(config)
    }

    /// Same as [`Self::initialize`] but skips logging setup.
    pub fn initialize_without_logging(config: AppConfig) -> anyhow::Result<Self> {
        info!("s3 engine initializing (logging managed externally)");
        Self::initialize_with_config(config)
    }

    fn initialize_with_config(config: AppConfig) -> anyhow::Result<Self> {
        config
            .validate()
            .map_err(|e| anyhow::anyhow!("invalid config for s3 backend: {e}"))?;

        let s3_cfg = config.backend.s3.clone();

        std::fs::create_dir_all(&s3_cfg.state_dir).map_err(|e| {
            anyhow::anyhow!(
                "failed to create s3 state_dir '{}': {e}",
                s3_cfg.state_dir.display()
            )
        })?;

        let rpc = Arc::new(JsonRpcClient::new(
            s3_cfg.socket_path.clone(),
            Duration::from_millis(s3_cfg.rpc_timeout_ms),
            Duration::from_millis(s3_cfg.rpc_connect_budget_ms),
        ));

        let probe_name = format!("__cbc_probe_{}", uuid::Uuid::new_v4().simple());
        match rpc.call_typed(
            "rcow_deactive_bdev",
            &serde_json::json!({ "device_name": probe_name }),
        ) {
            Ok(_) => {}
            Err(CubecowError::NotFound(_)) => {}
            Err(e) => {
                return Err(anyhow::anyhow!(
                    "failed to reach s3lvol at '{}': {e}",
                    s3_cfg.socket_path.display()
                ));
            }
        }

        let name_index = load_index_file(&s3_cfg.state_dir).map_err(|e| {
            anyhow::anyhow!(
                "failed to load s3 index at '{}': {e}",
                s3_cfg.state_dir.display()
            )
        })?;

        let leftovers: Vec<String> = name_index
            .keys()
            .filter(|n| n.starts_with(TMPCLONE_PREFIX))
            .cloned()
            .collect();
        for name in &leftovers {
            let _ = rpc.call_typed(
                "rcow_delete_lvol",
                &serde_json::json!({ "lvol_name": name }),
            );
        }
        let mut cleaned_index = name_index;
        cleaned_index.retain(|n, _| !n.starts_with(TMPCLONE_PREFIX));
        if !leftovers.is_empty() {
            warn!(
                count = leftovers.len(),
                "swept leftover __cbc_tmpclone_* entries at startup"
            );
            persist_index(&s3_cfg.state_dir, &cleaned_index)?;
        }

        let metrics = Arc::new(MetricsCollector::new());
        let mut volume_count: u64 = 0;
        let mut snapshot_count: u64 = 0;
        for kind in cleaned_index.values() {
            match kind {
                NameKind::Volume { .. } => volume_count += 1,
                NameKind::Snapshot { .. } => snapshot_count += 1,
            }
        }
        metrics.set(METRIC_VOLUME_COUNT, volume_count);
        metrics.set(METRIC_SNAPSHOT_COUNT, snapshot_count);

        info!(
            socket_path = %s3_cfg.socket_path.display(),
            state_dir = %s3_cfg.state_dir.display(),
            volume_count,
            snapshot_count,
            "s3 engine initialized"
        );

        Ok(Self {
            cfg: s3_cfg,
            rpc,
            name_index: RwLock::new(cleaned_index),
            metrics,
        })
    }

    fn validate_name(name: &str, kind: &str) -> CubecowResult<()> {
        if name.is_empty() {
            return Err(CubecowError::InvalidArg(format!("{kind} name is empty")));
        }
        if name == "." || name == ".." {
            return Err(CubecowError::InvalidArg(format!(
                "{kind} name '{name}' is reserved"
            )));
        }
        if name.contains('/') || name.contains('\0') {
            return Err(CubecowError::InvalidArg(format!(
                "{kind} name '{name}' contains an invalid character"
            )));
        }
        if name.starts_with('.') {
            return Err(CubecowError::InvalidArg(format!(
                "{kind} name '{name}' must not start with '.'"
            )));
        }
        if name.starts_with(TMPCLONE_PREFIX) {
            return Err(CubecowError::InvalidArg(format!(
                "{kind} name '{name}' uses the reserved '{TMPCLONE_PREFIX}' prefix"
            )));
        }
        Ok(())
    }

    fn size_bytes_to_gib(&self, size_bytes: u64) -> CubecowResult<u64> {
        if size_bytes == 0 {
            return Err(CubecowError::InvalidArg(
                "size_bytes must be > 0".to_string(),
            ));
        }
        let whole = size_bytes / BYTES_PER_GIB;
        let rem = size_bytes % BYTES_PER_GIB;
        match self.cfg.size_policy.as_str() {
            "round_up" => Ok(if rem == 0 { whole } else { whole + 1 }),
            "strict" => {
                if rem == 0 {
                    Ok(whole)
                } else {
                    Err(CubecowError::InvalidArg(format!(
                        "size_bytes = {size_bytes} is not a whole GiB multiple \
                         (size_policy = \"strict\")"
                    )))
                }
            }
            other => Err(CubecowError::ConfigError(format!(
                "unknown size_policy \"{other}\""
            ))),
        }
    }

    fn persist(&self, idx: &HashMap<String, NameKind>) -> CubecowResult<()> {
        persist_index(&self.cfg.state_dir, idx).map_err(CubecowError::from)
    }

    fn project_volume(name: &str, entry: &NameKind) -> Volume {
        match entry {
            NameKind::Volume {
                size_bytes,
                created_at,
                activated,
            } => Volume {
                name: name.to_string(),
                size_bytes: *size_bytes,
                device_path: activated
                    .as_ref()
                    .map(|b| b.device_path.clone())
                    .unwrap_or_default(),
                snapshot_count: 0,
                created_at: created_at.clone(),
                export_uuid: String::new(),
                export_status: String::new(),
                deletable: None,
            },
            NameKind::Snapshot {
                size_bytes,
                created_at,
                activated,
                export_uuid,
                ..
            } => Volume {
                name: name.to_string(),
                size_bytes: *size_bytes,
                device_path: activated
                    .as_ref()
                    .map(|b| b.device_path.clone())
                    .unwrap_or_default(),
                snapshot_count: 0,
                created_at: created_at.clone(),
                export_uuid: export_uuid.clone(),
                // Upload status is not materialised in the index;
                // callers who want it must go through
                // `get_volume_info`, which augments this projection
                // with a live `rcow_get_snapshot_status` RPC.
                export_status: String::new(),
                deletable: None,
            },
        }
    }

    fn project_snapshot(name: &str, entry: &NameKind) -> CubecowResult<Snapshot> {
        match entry {
            NameKind::Snapshot {
                origin_volume,
                size_bytes,
                created_at,
                activated,
                export_uuid,
            } => Ok(Snapshot {
                name: name.to_string(),
                size_bytes: *size_bytes,
                device_path: activated
                    .as_ref()
                    .map(|b| b.device_path.clone())
                    .unwrap_or_default(),
                origin_volume: origin_volume.clone(),
                created_at: created_at.clone(),
                export_uuid: export_uuid.clone(),
                export_status: String::new(),
                deletable: None,
            }),
            NameKind::Volume { .. } => Err(CubecowError::NotFound(format!(
                "snapshot '{name}' (a volume with that name exists)"
            ))),
        }
    }

    // Resolve authoritative geometry, including for closed blobs. The target's
    // stable bdev size must not be confused with its optional allocation bitmap.
    fn query_size_bytes(&self, name: &str) -> CubecowResult<u64> {
        let response = self
            .rpc
            .call_raw("rcow_get_lvol", &serde_json::json!({"lvol_name": name}))?;
        let geometry: serde_json::Value = serde_json::from_str(&extract_string_value(&response)?)
            .map_err(|e| {
            CubecowError::PreconditionFailed(format!("invalid geometry for {name}: {e}"))
        })?;
        let size = geometry
            .get("size_bytes")
            .and_then(|v| v.as_u64())
            .filter(|v| *v > 0)
            .or_else(|| {
                geometry
                    .get("total_clusters")?
                    .as_u64()?
                    .checked_mul(geometry.get("cluster_size")?.as_u64()?)
            })
            .filter(|v| *v > 0)
            .ok_or_else(|| {
                CubecowError::PreconditionFailed(format!(
                    "size of {name} is unknown, refusing zero-sized metadata"
                ))
            })?;
        Ok(size)
    }

    // Repair legacy imports lazily before returning or inheriting their size.
    fn refresh_unknown_size(&self, name: &str) -> CubecowResult<()> {
        let unknown = {
            let idx = self.name_index.read().expect("s3 name_index lock poisoned");
            match idx.get(name) {
                Some(
                    NameKind::Volume { size_bytes, .. } | NameKind::Snapshot { size_bytes, .. },
                ) => *size_bytes == 0,
                None => {
                    return Err(CubecowError::NotFound(format!(
                        "volume or snapshot '{name}'"
                    )))
                }
            }
        };
        if !unknown {
            return Ok(());
        }
        let actual = self.query_size_bytes(name)?;
        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        match idx.get_mut(name) {
            Some(NameKind::Volume { size_bytes, .. } | NameKind::Snapshot { size_bytes, .. }) => {
                // A concurrent resize may already have replaced the sentinel.
                if *size_bytes == 0 {
                    *size_bytes = actual;
                }
            }
            None => {
                return Err(CubecowError::NotFound(format!(
                    "volume or snapshot '{name}'"
                )))
            }
        }
        self.persist(&idx)
    }

    fn call_activate(&self, name: &str) -> CubecowResult<BdevInfo> {
        let resp = self.rpc.call_raw(
            "rcow_active_bdev",
            &serde_json::json!({ "device_name": name }),
        )?;
        let nested = extract_string_value(&resp)?;
        let mut info: BdevInfo = serde_json::from_str(&nested).map_err(|e| {
            CubecowError::PreconditionFailed(format!(
                "s3lvol rcow_active_bdev returned malformed nested payload: {e}"
            ))
        })?;

        let get_resp = self
            .rpc
            .call_raw("rcow_get_bdev", &serde_json::json!({ "device_name": name }))?;
        let get_nested = extract_string_value(&get_resp)?;
        let get_info: BdevInfo = serde_json::from_str(&get_nested).map_err(|e| {
            CubecowError::PreconditionFailed(format!(
                "s3lvol rcow_get_bdev returned malformed nested payload: {e}"
            ))
        })?;
        info.device_path = get_info.device_path;
        Ok(info)
    }
}

// ---------------------------------------------------------------------------
// Engine trait impl
// ---------------------------------------------------------------------------

impl Engine for S3Engine {
    fn create_volume(&self, name: &str, size_bytes: u64) -> CubecowResult<Volume> {
        Self::validate_name(name, "volume")?;
        let size_gib = self.size_bytes_to_gib(size_bytes)?;

        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        if idx.contains_key(name) {
            return Err(CubecowError::AlreadyExists(format!(
                "name '{name}' already exists in s3 namespace"
            )));
        }

        let created_at = Utc::now().to_rfc3339();
        idx.insert(
            name.to_string(),
            NameKind::Volume {
                size_bytes,
                created_at: created_at.clone(),
                activated: None,
            },
        );

        // Never adopt an orphan SPDK lvol when `cubecow`'s index had no entry for `name`:
        // an orphan may contain stale blocks, whereas callers (including sparse-full
        // memory snapshots) rely on freshly created volumes reading back as zero.
        // Because `idx` is write-locked and verified absent for `name`, perform one
        // bounded deactivate + delete + recreate retry on `AlreadyExists` so a crash
        // orphan does not permanently wedge subsequent retries for the same name.
        let create_params = serde_json::json!({
            "lvol_name": name,
            "size_gib": size_gib,
        });
        let rpc_res = match self.rpc.call_typed("rcow_create_lvol", &create_params) {
            Ok(v) => Ok(v),
            Err(CubecowError::AlreadyExists(_)) => {
                warn!(
                    volume = name,
                    "orphan SPDK lvol detected outside cubecow index; deleting and recreating"
                );
                let _ = self.rpc.call_typed(
                    "rcow_deactive_bdev",
                    &serde_json::json!({ "device_name": name }),
                );
                match self.rpc.call_typed(
                    "rcow_delete_lvol",
                    &serde_json::json!({ "lvol_name": name }),
                ) {
                    Ok(_) | Err(CubecowError::NotFound(_)) => {
                        self.rpc.call_typed("rcow_create_lvol", &create_params)
                    }
                    Err(del_err) => Err(CubecowError::AlreadyExists(format!(
                        "orphan SPDK lvol '{name}' exists outside cubecow index and could not be deleted: {del_err}"
                    ))),
                }
            }
            Err(e) => Err(e),
        };
        if let Err(e) = rpc_res {
            idx.remove(name);
            return Err(e);
        }

        // Persist the volume metadata before activation so that a
        // crash between `rcow_create_lvol` and `rcow_active_bdev`
        // leaves a consistent (created-but-not-activated) entry on
        // disk. Activation is idempotent and can be retried by the
        // caller via `activate_volume` after restart.
        if let Err(e) = self.persist(&idx) {
            let _ = self.rpc.call_typed(
                "rcow_delete_lvol",
                &serde_json::json!({ "lvol_name": name }),
            );
            idx.remove(name);
            return Err(e);
        }

        // Auto-activate: the design contract is "volume ⇄ device
        // lifetime". A freshly created volume must therefore be
        // returned with a usable `device_path`. Activation failure
        // rolls back the entire create so callers do not observe an
        // orphan lvol.
        let bdev = match self.call_activate(name) {
            Ok(b) => b,
            Err(e) => {
                warn!(
                    volume = name,
                    error = %e,
                    "s3 volume created but activation failed; rolling back"
                );
                let _ = self.rpc.call_typed(
                    "rcow_deactive_bdev",
                    &serde_json::json!({ "device_name": name }),
                );
                let _ = self.rpc.call_typed(
                    "rcow_delete_lvol",
                    &serde_json::json!({ "lvol_name": name }),
                );
                idx.remove(name);
                let _ = self.persist(&idx);
                return Err(e);
            }
        };

        let entry = NameKind::Volume {
            size_bytes,
            created_at,
            activated: Some(bdev),
        };
        idx.insert(name.to_string(), entry.clone());
        self.persist(&idx)?;

        self.metrics.inc(METRIC_VOLUME_COUNT);
        info!(volume = name, size_bytes, size_gib, "s3 volume created");
        Ok(Self::project_volume(name, &entry))
    }

    fn delete_volume(&self, name: &str) -> CubecowResult<()> {
        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        match idx.get(name) {
            Some(NameKind::Volume { .. }) => {}
            Some(NameKind::Snapshot { .. }) => {
                return Err(CubecowError::InvalidArg(format!(
                    "'{name}' is a snapshot; use delete_snapshot instead"
                )));
            }
            None => return Err(CubecowError::NotFound(format!("volume '{name}'"))),
        }

        let _ = self.rpc.call_typed(
            "rcow_deactive_bdev",
            &serde_json::json!({ "device_name": name }),
        );

        match self.rpc.call_typed(
            "rcow_delete_lvol",
            &serde_json::json!({ "lvol_name": name }),
        ) {
            Ok(_) => {}
            Err(CubecowError::NotFound(_)) => {}
            Err(e) => return Err(e),
        }

        idx.remove(name);
        self.persist(&idx)?;
        self.metrics.dec(METRIC_VOLUME_COUNT);
        info!(volume = name, "s3 volume deleted");
        Ok(())
    }

    fn resize_volume(&self, name: &str, new_size_bytes: u64) -> CubecowResult<(u64, u64)> {
        let new_size_gib = self.size_bytes_to_gib(new_size_bytes)?;
        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        let old_size = match idx.get(name) {
            Some(NameKind::Volume { size_bytes, .. }) => *size_bytes,
            Some(NameKind::Snapshot { .. }) => {
                return Err(CubecowError::InvalidArg(format!(
                    "'{name}' is a snapshot; cannot resize"
                )));
            }
            None => return Err(CubecowError::NotFound(format!("volume '{name}'"))),
        };
        if new_size_bytes < old_size {
            return Err(CubecowError::InvalidArg(format!(
                "shrinking is not supported (current={old_size}, requested={new_size_bytes})"
            )));
        }
        if new_size_bytes == old_size {
            return Ok((old_size, old_size));
        }

        match self.rpc.call_typed(
            "rcow_resize_lvol",
            &serde_json::json!({
                "lvol_name": name,
                "size_gib": new_size_gib,
            }),
        ) {
            Ok(_) => {}
            Err(CubecowError::PreconditionFailed(msg))
                if msg.to_lowercase().contains("new size") =>
            {
                debug!(volume = name, %msg, "s3lvol reports already at target size");
            }
            Err(e) => return Err(e),
        }

        if let Some(NameKind::Volume { size_bytes, .. }) = idx.get_mut(name) {
            *size_bytes = new_size_bytes;
        }
        self.persist(&idx)?;
        info!(
            volume = name,
            old_size,
            new_size = new_size_bytes,
            "s3 volume resized"
        );
        Ok((old_size, new_size_bytes))
    }

    fn get_volume_info(&self, name: &str) -> CubecowResult<Volume> {
        self.refresh_unknown_size(name)?;
        // Step 1: build the base projection under the read lock and
        // capture the snapshot's `export_uuid` (if any) so we can
        // query upload status outside the lock.
        let (mut view, export_uuid) = {
            let idx = self.name_index.read().expect("s3 name_index lock poisoned");
            let entry = idx
                .get(name)
                .ok_or_else(|| CubecowError::NotFound(format!("volume or snapshot '{name}'")))?;

            let mut view = Self::project_volume(name, entry);
            if let NameKind::Volume { .. } = entry {
                view.snapshot_count = idx
                    .iter()
                    .filter(|(_, k)| {
                        matches!(k, NameKind::Snapshot { origin_volume, .. } if origin_volume == name)
                    })
                    .count() as i32;
            }
            let uuid = match entry {
                NameKind::Snapshot { export_uuid, .. } if !export_uuid.is_empty() => {
                    Some(export_uuid.clone())
                }
                _ => None,
            };
            (view, uuid)
        };

        // Step 2: if the entry is an exported snapshot, refresh
        // upload status via the RPC contract documented in the S3
        // backend design doc §2.4 (`rcow_get_snapshot_status`). Any
        // RPC failure here is best-effort: we log and return the
        // base view with empty status fields rather than failing the
        // whole `get_volume_info` call, because upload progress is
        // an *observability* signal and callers who need it can
        // retry.
        if let Some(uuid) = export_uuid {
            match self.rpc.call_raw(
                "rcow_get_snapshot_status",
                &serde_json::json!({ "export_uuid": uuid }),
            ) {
                Ok(resp) => match extract_string_value(&resp) {
                    Ok(nested) => match parse_snapshot_status(&nested) {
                        Ok((status, deletable)) => {
                            view.export_status = status;
                            view.deletable = deletable;
                        }
                        Err(e) => warn!(
                            snapshot = name,
                            export_uuid = %uuid,
                            error = %e,
                            "s3 rcow_get_snapshot_status returned unparseable payload"
                        ),
                    },
                    Err(e) => warn!(
                        snapshot = name,
                        export_uuid = %uuid,
                        error = %e,
                        "s3 rcow_get_snapshot_status missing nested string_value"
                    ),
                },
                // A UUID returned by export_snapshot is registered while in
                // flight. Explicit absence after acceptance is terminal; a
                // transport failure remains unknown and may be polled again.
                Err(CubecowError::NotFound(_)) => {
                    // Runtime RPC is available before lvstore reattach/WAL
                    // replay finishes. Absence is authoritative only while
                    // this snapshot's owning store is loaded and queryable.
                    // Ask snapshot state atomically: reattach may finish
                    // between the UUID miss and this second request.
                    let missing = self
                        .rpc
                        .call_raw(
                            "rcow_get_snapshot_status",
                            &serde_json::json!({"snapshot_name":name}),
                        )
                        .and_then(|r| extract_string_value(&r))
                        .and_then(|nested| parse_snapshot_status(&nested))
                        .is_ok_and(|(status, _)| status == "NONE");
                    if missing {
                        view.export_status = "FAILED".to_owned();
                    }
                }
                Err(e) => warn!(
                    snapshot = name,
                    export_uuid = %uuid,
                    error = %e,
                    "s3 rcow_get_snapshot_status RPC failed"
                ),
            }
        }
        Ok(view)
    }

    fn get_volume_block_info(&self, name: &str) -> CubecowResult<VolumeBlockInfo> {
        let vol = self.get_volume_info(name)?;
        Ok(VolumeBlockInfo {
            num_blocks: vol.size_bytes / S3_BLOCK_SIZE as u64,
            block_size: S3_BLOCK_SIZE,
        })
    }

    fn list_volumes(
        &self,
        page_size: usize,
        page_token: Option<&str>,
    ) -> (Vec<Volume>, Option<String>, usize) {
        let idx = self.name_index.read().expect("s3 name_index lock poisoned");
        let mut names: Vec<String> = idx
            .iter()
            .filter(|(_, k)| matches!(k, NameKind::Volume { .. }))
            .map(|(name, _)| name.clone())
            .collect();
        names.sort();
        let total = names.len();

        let start = match page_token {
            Some(tok) => names.iter().position(|n| n == tok).unwrap_or(total),
            None => 0,
        };
        let effective_page_size = if page_size == 0 { total } else { page_size };
        let end = (start + effective_page_size).min(total);

        let mut out = Vec::with_capacity(end.saturating_sub(start));
        for name in &names[start..end] {
            if let Some(entry) = idx.get(name) {
                let mut v = Self::project_volume(name, entry);
                v.snapshot_count = idx
                    .iter()
                    .filter(|(_, k)| {
                        matches!(k, NameKind::Snapshot { origin_volume, .. } if origin_volume == name)
                    })
                    .count() as i32;
                out.push(v);
            }
        }
        let next_token = if end < total {
            Some(names[end].clone())
        } else {
            None
        };
        (out, next_token, total)
    }

    fn create_snapshot_from_volume(
        &self,
        source_name: &str,
        snapshot_name: &str,
        activate: bool,
    ) -> CubecowResult<Snapshot> {
        Self::validate_name(snapshot_name, "snapshot")?;
        self.refresh_unknown_size(source_name)?;

        let (ultimate_origin, size_bytes) = {
            let idx = self.name_index.read().expect("s3 name_index lock poisoned");
            match idx.get(source_name) {
                Some(NameKind::Volume { size_bytes, .. }) => (source_name.to_string(), *size_bytes),
                Some(NameKind::Snapshot { .. }) => {
                    return Err(CubecowError::InvalidArg(format!(
                        "'{source_name}' is a snapshot; create_snapshot_from_volume only accepts a volume as source"
                    )));
                }
                None => {
                    return Err(CubecowError::NotFound(format!(
                        "source '{source_name}' for snapshot"
                    )));
                }
            }
        };

        // Reserve the snapshot name so a concurrent create cannot race.
        {
            let mut idx = self
                .name_index
                .write()
                .expect("s3 name_index lock poisoned");
            if idx.contains_key(snapshot_name) {
                return Err(CubecowError::AlreadyExists(format!(
                    "name '{snapshot_name}' already exists in s3 namespace"
                )));
            }
            idx.insert(
                snapshot_name.to_string(),
                NameKind::Snapshot {
                    origin_volume: ultimate_origin.clone(),
                    size_bytes,
                    created_at: Utc::now().to_rfc3339(),
                    activated: None,
                    export_uuid: String::new(),
                },
            );
        }

        let rpc_res = self
            .rpc
            .call_typed(
                "rcow_create_snapshot",
                &serde_json::json!({
                    "lvol_name": source_name,
                    "snapshot_name": snapshot_name,
                }),
            )
            .map(|_| ());
        if let Err(e) = rpc_res {
            let mut idx = self
                .name_index
                .write()
                .expect("s3 name_index lock poisoned");
            idx.remove(snapshot_name);
            return Err(e);
        }

        let bdev = if activate {
            match self.call_activate(snapshot_name) {
                Ok(b) => Some(b),
                Err(e) => {
                    warn!(
                        snapshot = snapshot_name,
                        error = %e,
                        "s3 snapshot activation failed; leaving snapshot for retry"
                    );
                    let mut idx = self
                        .name_index
                        .write()
                        .expect("s3 name_index lock poisoned");
                    idx.remove(snapshot_name);
                    return Err(e);
                }
            }
        } else {
            None
        };

        let final_entry = NameKind::Snapshot {
            origin_volume: ultimate_origin.clone(),
            size_bytes,
            created_at: Utc::now().to_rfc3339(),
            activated: bdev,
            export_uuid: String::new(),
        };
        {
            let mut idx = self
                .name_index
                .write()
                .expect("s3 name_index lock poisoned");
            idx.insert(snapshot_name.to_string(), final_entry.clone());
            self.persist(&idx)?;
        }
        self.metrics.inc(METRIC_SNAPSHOT_COUNT);
        info!(
            snapshot = snapshot_name,
            source = source_name,
            origin_volume = %ultimate_origin,
            activate,
            "s3 snapshot created"
        );
        Self::project_snapshot(snapshot_name, &final_entry)
    }

    fn create_volume_from_snapshot(
        &self,
        source_snapshot: &str,
        volume_name: &str,
    ) -> CubecowResult<Volume> {
        Self::validate_name(volume_name, "volume")?;
        self.refresh_unknown_size(source_snapshot)?;

        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");

        // The source must be an existing snapshot. Cloning from a
        // writable volume is intentionally rejected — callers who
        // want a copy of a volume should snapshot it first and then
        // clone the snapshot, so the RPC intent stays honest with
        // the s3lvol `rcow_create_clone` semantics (its `snapshot_name`
        // parameter is required to name an existing snapshot).
        let size_bytes = match idx.get(source_snapshot) {
            Some(NameKind::Snapshot { size_bytes, .. }) => *size_bytes,
            Some(NameKind::Volume { .. }) => {
                return Err(CubecowError::InvalidArg(format!(
                    "'{source_snapshot}' is a volume; \
                     create_volume_from_snapshot requires a snapshot as source"
                )));
            }
            None => {
                return Err(CubecowError::NotFound(format!(
                    "snapshot '{source_snapshot}'"
                )));
            }
        };
        if idx.contains_key(volume_name) {
            return Err(CubecowError::AlreadyExists(format!(
                "name '{volume_name}' already exists in s3 namespace"
            )));
        }

        self.rpc.call_typed(
            "rcow_create_clone",
            &serde_json::json!({
                "snapshot_name": source_snapshot,
                "clone_name": volume_name,
            }),
        )?;

        // Auto-activate: mirror `create_volume`'s "volume ⇄ device
        // lifetime" contract. Activation failure rolls back the whole
        // create so callers never observe an orphan lvol. Because the
        // index entry is only inserted after activation succeeds, a
        // crash between `rcow_create_clone` and `rcow_active_bdev`
        // leaves an orphan lvol on the s3lvol side — the startup
        // sweep in `initialize_with_config` is responsible for
        // reconciling that, same as for `create_volume`.
        let bdev = match self.call_activate(volume_name) {
            Ok(b) => b,
            Err(e) => {
                warn!(
                    volume = volume_name,
                    source_snapshot,
                    error = %e,
                    "s3 clone created but activation failed; rolling back"
                );
                let _ = self.rpc.call_typed(
                    "rcow_deactive_bdev",
                    &serde_json::json!({ "device_name": volume_name }),
                );
                let _ = self.rpc.call_typed(
                    "rcow_delete_lvol",
                    &serde_json::json!({ "lvol_name": volume_name }),
                );
                return Err(e);
            }
        };

        let entry = NameKind::Volume {
            size_bytes,
            created_at: Utc::now().to_rfc3339(),
            activated: Some(bdev),
        };
        idx.insert(volume_name.to_string(), entry.clone());
        self.persist(&idx)?;

        self.metrics.inc(METRIC_VOLUME_COUNT);
        info!(
            volume = volume_name,
            source_snapshot, size_bytes, "s3 writable volume derived from snapshot"
        );
        Ok(Self::project_volume(volume_name, &entry))
    }

    fn delete_snapshot(&self, snapshot_name: &str) -> CubecowResult<()> {
        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        match idx.get(snapshot_name) {
            Some(NameKind::Snapshot { .. }) => {}
            Some(NameKind::Volume { .. }) => {
                return Err(CubecowError::InvalidArg(format!(
                    "'{snapshot_name}' is a volume; use delete_volume instead"
                )));
            }
            None => {
                return Err(CubecowError::NotFound(format!(
                    "snapshot '{snapshot_name}'"
                )));
            }
        }

        // Lifecycle rule: a snapshot may have been directly activated
        // as a block device (`activate_volume` supports snapshots
        // natively). We therefore always attempt `rcow_deactive_bdev`
        // first — it is idempotent and cheap. Snapshots that were
        // never activated will see the RPC return successfully with
        // `already_deactivated`.
        let _ = self.rpc.call_typed(
            "rcow_deactive_bdev",
            &serde_json::json!({ "device_name": snapshot_name }),
        );
        match self.rpc.call_typed(
            "rcow_delete_lvol",
            &serde_json::json!({ "lvol_name": snapshot_name }),
        ) {
            Ok(_) => {}
            Err(CubecowError::NotFound(_)) => {}
            Err(e) => return Err(e),
        }

        idx.remove(snapshot_name);
        self.persist(&idx)?;
        self.metrics.dec(METRIC_SNAPSHOT_COUNT);
        info!(snapshot = snapshot_name, "s3 snapshot deleted");
        Ok(())
    }

    fn list_snapshots(
        &self,
        volume_name: &str,
        page_size: usize,
        page_token: Option<&str>,
    ) -> (Vec<Snapshot>, Option<String>) {
        let idx = self.name_index.read().expect("s3 name_index lock poisoned");
        if !matches!(idx.get(volume_name), Some(NameKind::Volume { .. })) {
            return (Vec::new(), None);
        }
        let mut names: Vec<String> = idx
            .iter()
            .filter_map(|(n, k)| match k {
                NameKind::Snapshot { origin_volume, .. } if origin_volume == volume_name => {
                    Some(n.clone())
                }
                _ => None,
            })
            .collect();
        names.sort();
        let total = names.len();

        let start = match page_token {
            Some(tok) => names.iter().position(|n| n == tok).unwrap_or(total),
            None => 0,
        };
        let effective_page_size = if page_size == 0 { total } else { page_size };
        let end = (start + effective_page_size).min(total);

        let mut out = Vec::with_capacity(end.saturating_sub(start));
        for name in &names[start..end] {
            if let Some(entry) = idx.get(name) {
                if let Ok(s) = Self::project_snapshot(name, entry) {
                    out.push(s);
                }
            }
        }
        let next_token = if end < total {
            Some(names[end].clone())
        } else {
            None
        };
        (out, next_token)
    }

    fn activate_volume(&self, name: &str) -> CubecowResult<Volume> {
        // Both writable volumes and read-only snapshots can be
        // directly activated as an nvmf block device on the s3lvol
        // side. `rcow_active_bdev` + `rcow_get_bdev` are the only
        // steps required — there is no need to derive a paired
        // writable clone. Callers who want a writable working copy
        // of a snapshot should explicitly `create_snapshot_from_volume`-then-
        // `activate` a clone (i.e. use snapshot-of-snapshot flatten
        // + activation) rather than piggy-back on this call.
        {
            let idx = self.name_index.read().expect("s3 name_index lock poisoned");
            if !idx.contains_key(name) {
                return Err(CubecowError::NotFound(format!(
                    "volume or snapshot '{name}'"
                )));
            }
        }

        let info = self.call_activate(name)?;

        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        // `delete_volume` holds this lock across its own RPCs and then
        // removes the name, so the entry can disappear during
        // `call_activate`. That is a lost race, not a broken invariant:
        // panicking while this guard is held poisons `name_index`, and the
        // FFI `catch_unwind` leaves the process up with every later volume
        // op failing until restart.
        //
        // The best-effort detach stays under the write guard: the RPC is
        // keyed only by name, so releasing the guard first would let a
        // concurrent `create_volume` re-create the name and have its fresh
        // bdev torn down by this stale detach.
        let Some(entry) = idx.get_mut(name) else {
            let _ = self.rpc.call_typed(
                "rcow_deactive_bdev",
                &serde_json::json!({ "device_name": name }),
            );
            return Err(CubecowError::NotFound(format!(
                "volume or snapshot '{name}'"
            )));
        };
        match entry {
            NameKind::Volume { activated, .. } => *activated = Some(info.clone()),
            NameKind::Snapshot { activated, .. } => *activated = Some(info.clone()),
        }
        let projected = Self::project_volume(name, entry);
        self.persist(&idx)?;

        debug!(name, device_path = %info.device_path, "s3 volume/snapshot activated");
        Ok(projected)
    }

    fn deactivate_volume(&self, name: &str) -> CubecowResult<()> {
        {
            let idx = self.name_index.read().expect("s3 name_index lock poisoned");
            if !idx.contains_key(name) {
                return Err(CubecowError::NotFound(format!(
                    "volume or snapshot '{name}'"
                )));
            }
        }
        match self.rpc.call_typed(
            "rcow_deactive_bdev",
            &serde_json::json!({ "device_name": name }),
        ) {
            Ok(_) => {}
            Err(CubecowError::NotFound(_)) => {}
            Err(e) => return Err(e),
        }
        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        if let Some(entry) = idx.get_mut(name) {
            match entry {
                NameKind::Volume { activated, .. } => *activated = None,
                NameKind::Snapshot { activated, .. } => *activated = None,
            }
        }
        self.persist(&idx)?;
        debug!(name, "s3 volume deactivated");
        Ok(())
    }

    fn export_snapshot(&self, snapshot_name: &str) -> CubecowResult<String> {
        {
            let idx = self.name_index.read().expect("s3 name_index lock poisoned");
            match idx.get(snapshot_name) {
                Some(NameKind::Snapshot { .. }) => {}
                Some(NameKind::Volume { .. }) => {
                    return Err(CubecowError::InvalidArg(format!(
                        "'{snapshot_name}' is a volume; only snapshots are exportable"
                    )));
                }
                None => {
                    return Err(CubecowError::NotFound(format!(
                        "snapshot '{snapshot_name}'"
                    )));
                }
            }
        }
        let resp = self.rpc.call_raw(
            "rcow_export_snapshot",
            &serde_json::json!({ "snapshot_name": snapshot_name }),
        )?;
        let export_uuid = extract_string_value(&resp)?;

        // Persist the export_uuid on the snapshot's index entry so
        // subsequent `get_volume_info` calls can query upload
        // progress via `rcow_get_snapshot_status` without needing
        // the caller to re-supply the uuid. A snapshot that has been
        // exported more than once keeps the most recent uuid — the
        // RPC contract guarantees uuids for the same snapshot are
        // stable, but re-persisting is a cheap no-op either way.
        {
            let mut idx = self
                .name_index
                .write()
                .expect("s3 name_index lock poisoned");
            if let Some(NameKind::Snapshot {
                export_uuid: slot, ..
            }) = idx.get_mut(snapshot_name)
            {
                *slot = export_uuid.clone();
            }
            self.persist(&idx)?;
        }

        info!(snapshot = snapshot_name, %export_uuid, "s3 snapshot exported");
        Ok(export_uuid)
    }

    fn import_lvol(&self, lvol_name: &str, export_uuid: &str) -> CubecowResult<Volume> {
        Self::validate_name(lvol_name, "volume")?;
        if export_uuid.is_empty() {
            return Err(CubecowError::InvalidArg(
                "export_uuid must not be empty".to_string(),
            ));
        }

        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");
        if idx.contains_key(lvol_name) {
            return Err(CubecowError::AlreadyExists(format!(
                "name '{lvol_name}' already exists in s3 namespace"
            )));
        }

        match self.rpc.call_typed(
            "rcow_import_lvol",
            &serde_json::json!({
                "lvol_name": lvol_name,
                "export_uuid": export_uuid,
                "decouple": false,
            }),
        ) {
            Ok(_) => {}
            Err(CubecowError::AlreadyExists(_)) => {}
            Err(e) => return Err(e),
        }

        // The imported volume's exact size in bytes is unknown at
        // this point; record 0 as a sentinel. Persist the (not-yet-
        // activated) entry first so a crash between `rcow_import_lvol`
        // and `rcow_active_bdev` still leaves a consistent record on
        // disk that can be re-activated after restart.
        let created_at = Utc::now().to_rfc3339();
        idx.insert(
            lvol_name.to_string(),
            NameKind::Volume {
                size_bytes: 0,
                created_at: created_at.clone(),
                activated: None,
            },
        );
        if let Err(e) = self.persist(&idx) {
            let _ = self.rpc.call_typed(
                "rcow_delete_lvol",
                &serde_json::json!({ "lvol_name": lvol_name }),
            );
            idx.remove(lvol_name);
            return Err(e);
        }

        // Auto-activate: the API contract documented in
        // `docs/design/zh/cubecow-api.md` §import_lvol requires that
        // the returned Volume be "立即可用、device_path 非空". Mirror
        // the `create_volume` rollback pattern on activation failure
        // so callers never observe an orphan imported lvol.
        let bdev = match self.call_activate(lvol_name) {
            Ok(b) => b,
            Err(e) => {
                warn!(
                    lvol = lvol_name,
                    error = %e,
                    "s3 lvol imported but activation failed; rolling back"
                );
                let _ = self.rpc.call_typed(
                    "rcow_deactive_bdev",
                    &serde_json::json!({ "device_name": lvol_name }),
                );
                let _ = self.rpc.call_typed(
                    "rcow_delete_lvol",
                    &serde_json::json!({ "lvol_name": lvol_name }),
                );
                idx.remove(lvol_name);
                let _ = self.persist(&idx);
                return Err(e);
            }
        };

        let size_bytes = match self.query_size_bytes(lvol_name) {
            Ok(size) => size,
            Err(e) => {
                let _ = self.rpc.call_typed(
                    "rcow_deactive_bdev",
                    &serde_json::json!({"device_name": lvol_name}),
                );
                match self.rpc.call_typed(
                    "rcow_delete_lvol",
                    &serde_json::json!({"lvol_name": lvol_name}),
                ) {
                    Ok(_) | Err(CubecowError::NotFound(_)) => {
                        idx.remove(lvol_name);
                        self.persist(&idx)?;
                        return Err(e);
                    }
                    Err(cleanup) => {
                        // Keep the import addressable for cleanup/recovery if
                        // the same outage prevented deleting native resources.
                        idx.insert(
                            lvol_name.to_owned(),
                            NameKind::Volume {
                                size_bytes: 0,
                                created_at,
                                activated: Some(bdev),
                            },
                        );
                        self.persist(&idx)?;
                        return Err(CubecowError::PreconditionFailed(format!(
                            "{e}; rollback failed: {cleanup}; import retained for recovery"
                        )));
                    }
                }
            }
        };
        let entry = NameKind::Volume {
            size_bytes,
            created_at,
            activated: Some(bdev),
        };
        idx.insert(lvol_name.to_string(), entry.clone());
        self.persist(&idx)?;

        self.metrics.inc(METRIC_VOLUME_COUNT);
        info!(lvol = lvol_name, %export_uuid, "s3 volume imported");
        Ok(Self::project_volume(lvol_name, &entry))
    }

    fn reset_node_storage(&self) -> CubecowResult<()> {
        let mut idx = self
            .name_index
            .write()
            .expect("s3 name_index lock poisoned");

        // Delete snapshots before volumes so origin-lvol delete does
        // not trip a "still referenced" precondition in s3lvol.
        let mut ordered: Vec<(String, NameKind)> = idx.drain().collect();
        ordered.sort_by_key(|(_, k)| match k {
            NameKind::Snapshot { .. } => 0,
            NameKind::Volume { .. } => 1,
        });

        let mut errs: Vec<String> = Vec::new();
        for (name, _kind) in &ordered {
            let _ = self.rpc.call_typed(
                "rcow_deactive_bdev",
                &serde_json::json!({ "device_name": name }),
            );
            match self.rpc.call_typed(
                "rcow_delete_lvol",
                &serde_json::json!({ "lvol_name": name }),
            ) {
                Ok(_) => {}
                Err(CubecowError::NotFound(_)) => {}
                Err(e) => errs.push(format!("{name}: {e}")),
            }
        }

        // Wipe the local index regardless of individual RPC failures;
        // collected errors are surfaced together at the end.
        idx.clear();
        self.persist(&idx)?;
        self.metrics.set(METRIC_VOLUME_COUNT, 0);
        self.metrics.set(METRIC_SNAPSHOT_COUNT, 0);

        if errs.is_empty() {
            info!(cleared = ordered.len(), "s3 node storage reset");
            Ok(())
        } else {
            Err(CubecowError::PreconditionFailed(format!(
                "s3 reset_node_storage: {} entries failed to delete: {}",
                errs.len(),
                errs.join("; ")
            )))
        }
    }

    fn metrics(&self) -> HashMap<String, u64> {
        self.metrics.set(METRIC_TOTAL_BYTES, 0);
        self.metrics.set(METRIC_USED_BYTES, 0);
        self.metrics.snapshot()
    }
}

// ---------------------------------------------------------------------------
// JSON-RPC client over UnixStream
// ---------------------------------------------------------------------------

// Connection establishment is retried (see `call_raw`) and nothing more:
// a failure reaches the caller as an error. There is deliberately no
// watchdog that deactivates volumes or marks the node NotReady when the
// endpoint stays unreachable — a control-plane outage must not become a
// data-plane action, and the upgrade orchestrator owns the decision to
// give up.
struct JsonRpcClient {
    socket_path: PathBuf,
    timeout: Duration,
    connect_budget: Duration,
    next_id: AtomicU64,
    conn: Mutex<Option<UnixStream>>,
}

impl JsonRpcClient {
    fn new(socket_path: PathBuf, timeout: Duration, connect_budget: Duration) -> Self {
        Self {
            socket_path,
            timeout,
            connect_budget,
            next_id: AtomicU64::new(1),
            conn: Mutex::new(None),
        }
    }

    /// Wire-level call: returns the JSON-RPC `result` field on success.
    fn call_raw(
        &self,
        method: &str,
        params: &serde_json::Value,
    ) -> CubecowResult<serde_json::Value> {
        let id = self.next_id.fetch_add(1, Ordering::Relaxed);
        let req = serde_json::json!({
            "jsonrpc": "2.0",
            "method": method,
            "params": params,
            "id": id,
        });

        // One clock covers the whole call, queueing for the connection
        // included -- so the budget a caller configured is the ceiling on how
        // long it blocks, not a fresh allowance handed out after it has
        // already waited behind another caller. Only connection establishment
        // retries: a JSON-RPC error response is an answer and returns
        // immediately, because retrying a real error would turn a fast,
        // correct failure into a slow one.
        let deadline = Instant::now() + self.connect_budget;

        let mut guard = self.conn.lock().map_err(|_| {
            CubecowError::PreconditionFailed("s3lvol rpc mutex poisoned".to_string())
        })?;

        let mut retries = 0u32;
        let mut redialed = false;

        loop {
            if guard.is_none() {
                match self.dial() {
                    Ok(s) => *guard = Some(s),
                    Err(e) => {
                        let backoff = connect_backoff(retries);
                        retries += 1;
                        if Instant::now() + backoff > deadline {
                            return Err(CubecowError::PreconditionFailed(format!(
                                "s3lvol rpc: connect '{}' failed: {e}",
                                self.socket_path.display()
                            )));
                        }
                        std::thread::sleep(backoff);
                        continue;
                    }
                }
            }
            let stream = guard.as_mut().unwrap();

            let mut framed = serde_json::to_vec(&req).map_err(|e| {
                CubecowError::PreconditionFailed(format!("s3lvol rpc: encode: {e}"))
            })?;
            framed.push(b'\n');

            match stream.write_all(&framed).and_then(|_| stream.flush()) {
                Ok(()) => {}
                Err(e)
                    if !redialed
                        && matches!(
                            e.kind(),
                            ErrorKind::BrokenPipe
                                | ErrorKind::ConnectionReset
                                | ErrorKind::Interrupted
                        ) =>
                {
                    // BrokenPipe / ConnectionReset: peer closed the socket.
                    // Interrupted (EINTR): the write was aborted by a signal
                    // before any bytes were committed to the peer; the socket
                    // itself is still healthy but we cannot know how much of
                    // `framed` was buffered, so drop the connection and
                    // redial to guarantee a clean request boundary.
                    redialed = true;
                    *guard = None;
                    continue;
                }
                Err(e) => {
                    return Err(CubecowError::PreconditionFailed(format!(
                        "s3lvol rpc: write {method}: {e}"
                    )));
                }
            }

            let response_bytes = match read_line(stream) {
                Ok(v) => v,
                Err(e)
                    if !redialed
                        && matches!(
                            e.kind(),
                            ErrorKind::BrokenPipe
                                | ErrorKind::ConnectionReset
                                | ErrorKind::UnexpectedEof
                                | ErrorKind::Interrupted
                        ) =>
                {
                    // `read_line` already retries EINTR in place, so seeing
                    // `Interrupted` here means the retry loop itself was
                    // interrupted repeatedly or that a nested reader bubbled
                    // EINTR up unchanged. Either way the framing on the
                    // current connection is no longer trustworthy (part of a
                    // response may still be queued in the kernel buffer), so
                    // drop the socket and redial before retrying the RPC.
                    redialed = true;
                    *guard = None;
                    continue;
                }
                Err(e) => {
                    return Err(CubecowError::PreconditionFailed(format!(
                        "s3lvol rpc: read {method}: {e}"
                    )));
                }
            };

            let resp: serde_json::Value = serde_json::from_slice(&response_bytes).map_err(|e| {
                CubecowError::PreconditionFailed(format!("s3lvol rpc: decode {method}: {e}"))
            })?;

            // Depth-in-defence against frame desync on a long-lived
            // connection: JSON-RPC 2.0 mandates that the response `id`
            // equals the request `id`. If it does not, a stale response
            // from a previously interrupted RPC is still sitting in the
            // socket buffer, so we drop the connection and retry once on
            // a fresh one instead of returning the wrong result.
            let resp_id = resp.get("id").and_then(|v| v.as_u64());
            if resp_id != Some(id) {
                *guard = None;
                if !redialed {
                    redialed = true;
                    continue;
                }
                return Err(CubecowError::PreconditionFailed(format!(
                    "s3lvol rpc: id mismatch on {method}: expected {id}, got {resp_id:?}"
                )));
            }

            if let Some(err) = resp.get("error") {
                let msg = err
                    .get("message")
                    .and_then(|m| m.as_str())
                    .unwrap_or("unknown error");
                return Err(map_rpc_error(msg));
            }

            let result = resp
                .get("result")
                .cloned()
                .unwrap_or(serde_json::Value::Null);

            if let Some(bv) = result.get("bool_value").and_then(|v| v.as_bool()) {
                if !bv {
                    let msg = result
                        .get("string_value")
                        .and_then(|v| v.as_str())
                        .unwrap_or("s3lvol reported failure");
                    return Err(map_rpc_error(msg));
                }
            }
            return Ok(result);
        }
    }

    /// Convenience wrapper for callers that only care about success.
    fn call_typed(
        &self,
        method: &str,
        params: &serde_json::Value,
    ) -> CubecowResult<serde_json::Value> {
        self.call_raw(method, params)
    }

    fn dial(&self) -> std::io::Result<UnixStream> {
        let s = UnixStream::connect(&self.socket_path)?;
        s.set_read_timeout(Some(self.timeout))?;
        s.set_write_timeout(Some(self.timeout))?;
        Ok(s)
    }
}

/// Backoff between connection retries: 100ms doubling to a 2s ceiling. The
/// floor keeps a down endpoint from being hammered; the ceiling bounds how
/// stale the retry can be once the socket reappears.
fn connect_backoff(retries: u32) -> Duration {
    // Clamp the shift amount, not the result: a shift that pushes every set bit
    // of 100 out of the word truncates to 0, which is a zero-length sleep
    // rather than the ceiling above.
    let ms = (100u64 << retries.min(5)).min(2_000);
    Duration::from_millis(ms)
}

/// Read a single `\n`-terminated JSON line from the stream. The line
/// terminator itself is discarded.
///
/// `read(2)` on the underlying `UnixStream` may return `EINTR`
/// (`ErrorKind::Interrupted`) whenever the process is delivered a
/// signal before any byte has been transferred — this is expected
/// under runtimes that use signals for preemption (e.g. Go's SIGURG,
/// GDB attach, cgroup freeze/thaw, SIGALRM based timers). Per the
/// standard I/O convention we treat `Interrupted` as "try the syscall
/// again", so a single-byte read that was interrupted mid-frame does
/// not fail the whole RPC and, crucially, does not desynchronise the
/// JSON-RPC framing on the shared connection.
fn read_line(stream: &mut UnixStream) -> std::io::Result<Vec<u8>> {
    let mut out = Vec::with_capacity(256);
    let mut buf = [0u8; 1];
    loop {
        let n = match stream.read(&mut buf) {
            Ok(n) => n,
            Err(ref e) if e.kind() == ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        };
        if n == 0 {
            return Err(std::io::Error::new(
                ErrorKind::UnexpectedEof,
                "s3lvol closed connection mid-frame",
            ));
        }
        if buf[0] == b'\n' {
            return Ok(out);
        }
        out.push(buf[0]);
    }
}

/// Extract the `string_value` field from a common-shape response.
fn extract_string_value(resp: &serde_json::Value) -> CubecowResult<String> {
    resp.get("string_value")
        .and_then(|v| v.as_str())
        .map(|s| s.to_string())
        .ok_or_else(|| {
            CubecowError::PreconditionFailed(
                "s3lvol response missing 'string_value' field".to_string(),
            )
        })
}

/// Parse the nested JSON payload returned by `rcow_get_snapshot_status`.
///
/// The wire format documented in `S3LVOL-RPC接口.md` is:
///
/// ```json
/// {
///   "export_status": "NONE" | "INPROGRESS" | "DONE",
///   "deletable":     "YES"  | "NO"
/// }
/// ```
///
/// The `export_status` key contains a **space** — that is not a typo
/// on our side. `deletable` is a stringly-typed YES/NO flag that we
/// normalise to `Option<bool>` (`None` when the field is missing or
/// carries an unrecognised value).
fn parse_snapshot_status(nested: &str) -> CubecowResult<(String, Option<bool>)> {
    let v: serde_json::Value = serde_json::from_str(nested).map_err(|e| {
        CubecowError::PreconditionFailed(format!(
            "s3lvol rcow_get_snapshot_status: malformed nested JSON: {e}"
        ))
    })?;
    let status = v
        .get("export_status")
        .and_then(|s| s.as_str())
        .unwrap_or("")
        .to_string();
    let deletable = v.get("deletable").and_then(|s| s.as_str()).and_then(|s| {
        match s.to_ascii_uppercase().as_str() {
            "YES" => Some(true),
            "NO" => Some(false),
            _ => None,
        }
    });
    Ok((status, deletable))
}

/// Map an s3lvol textual error into the closest [`CubecowError`].
fn map_rpc_error(msg: &str) -> CubecowError {
    let lower = msg.to_lowercase();
    if lower.contains("already exists") || lower.contains("already exist") {
        CubecowError::AlreadyExists(msg.to_string())
    } else if lower.contains("not found")
        || lower.contains("no such")
        || lower.contains("does not exist")
    {
        CubecowError::NotFound(msg.to_string())
    } else {
        CubecowError::PreconditionFailed(format!("s3lvol rpc: {msg}"))
    }
}

// ---------------------------------------------------------------------------
// Index file persistence
// ---------------------------------------------------------------------------

fn index_paths(state_dir: &Path) -> (PathBuf, PathBuf) {
    (
        state_dir.join(INDEX_FILE_NAME),
        state_dir.join(INDEX_TMP_FILE_NAME),
    )
}

/// Load the on-disk index. A missing file yields an empty index.
fn load_index_file(state_dir: &Path) -> std::io::Result<HashMap<String, NameKind>> {
    let (index_path, tmp_path) = index_paths(state_dir);
    let _ = std::fs::remove_file(&tmp_path);

    let raw = match std::fs::read(&index_path) {
        Ok(v) => v,
        Err(e) if e.kind() == ErrorKind::NotFound => return Ok(HashMap::new()),
        Err(e) => return Err(e),
    };
    let parsed: IndexFile = serde_json::from_slice(&raw).map_err(|e| {
        std::io::Error::new(
            ErrorKind::InvalidData,
            format!("failed to parse s3 index.json: {e}"),
        )
    })?;

    let mut out = HashMap::with_capacity(parsed.entries.len());
    for e in parsed.entries {
        out.insert(e.name, e.kind);
    }
    Ok(out)
}

/// Persist the in-memory index atomically via `write → fsync → rename`.
fn persist_index(state_dir: &Path, idx: &HashMap<String, NameKind>) -> std::io::Result<()> {
    let mut entries: Vec<IndexEntry> = idx
        .iter()
        .map(|(name, kind)| IndexEntry {
            name: name.clone(),
            kind: kind.clone(),
        })
        .collect();
    entries.sort_by(|a, b| a.name.cmp(&b.name));
    let file = IndexFile {
        version: 1,
        entries,
    };
    let payload = serde_json::to_vec_pretty(&file).map_err(|e| {
        std::io::Error::new(
            ErrorKind::InvalidData,
            format!("failed to serialise s3 index.json: {e}"),
        )
    })?;

    let (final_path, tmp_path) = index_paths(state_dir);
    {
        let mut f = std::fs::OpenOptions::new()
            .create(true)
            .write(true)
            .truncate(true)
            .open(&tmp_path)?;
        f.write_all(&payload)?;
        f.sync_all()?;
    }
    std::fs::rename(&tmp_path, &final_path)?;
    if let Ok(dir) = std::fs::File::open(state_dir) {
        let _ = dir.sync_all();
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;

    // Drive the actual import/clone/status implementation over a Unix RPC socket.
    fn crossnode_rpc_case(label: &'static str, fail_size: bool, body: impl FnOnce(&S3Engine)) {
        use std::io::{BufRead, BufReader};
        use std::os::unix::net::UnixListener;
        let dir = std::env::temp_dir().join(format!("cow-cross-{}-{}", std::process::id(), label));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("rpc.sock");
        let _ = std::fs::remove_file(&path);
        let listener = UnixListener::bind(&path).unwrap();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(5)))
                .unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).unwrap_or(0) == 0 {
                    break;
                }
                let req: serde_json::Value = serde_json::from_str(&line).unwrap();
                let method = req["method"].as_str().unwrap();
                let mut ok = true;
                let value = match method {
                    "rcow_get_lvol" if label == "zero-geometry" => serde_json::json!({"size_bytes":0,"total_clusters":0,"cluster_size":1048576}).to_string(),
                    "rcow_get_lvol" if label == "overflow-geometry" => serde_json::json!({"size_bytes":0,"total_clusters":u64::MAX,"cluster_size":2}).to_string(),
                    "rcow_get_lvol" if label == "loading" => {ok=false; "lvol not found".to_owned()},
                    "rcow_deactive_bdev" | "rcow_delete_lvol" if label == "cleanup-fails" => {ok=false; "target temporarily busy".to_owned()},
                    "rcow_get_lvol" if fail_size => { ok = false; "geometry unavailable".to_owned() },
                    // Stable bdev geometry remains available when the blob is closed.
                    "rcow_get_lvol" => serde_json::json!({"size_bytes":4*BYTES_PER_GIB,"cluster_size":1048576,"total_clusters":0}).to_string(),
                    "rcow_active_bdev" | "rcow_get_bdev" => serde_json::json!({"device_name":"import","uuid":"u","nqn":"n","subsys":1,"nsid":1,"device_path":"/dev/test"}).to_string(),
                    "rcow_get_snapshot_status" if req["params"].get("snapshot_name").is_some() => {
                        if label == "loading" { ok=false; "snapshot not found".to_owned() }
                        else { serde_json::json!({"export_status":if label == "reattach-race" {"DONE"} else {"NONE"}}).to_string() }
                    },
                    "rcow_get_snapshot_status" => { ok = false; if label == "transient" { "temporarily busy".to_owned() } else { "export 'gone-export' does not exist".to_owned() } },
                    _ => "ok".to_owned(),
                };
                let reply = serde_json::json!({"jsonrpc":"2.0","id":req["id"],"result":{"bool_value":ok,"string_value":value}});
                writeln!(stream, "{reply}").unwrap();
            }
        });
        let cfg = S3Config {
            socket_path: path,
            state_dir: dir.clone(),
            rpc_timeout_ms: 1000,
            rpc_connect_budget_ms: 1000,
            ..S3Config::default()
        };
        let engine = S3Engine {
            rpc: Arc::new(JsonRpcClient::new(
                cfg.socket_path.clone(),
                Duration::from_secs(1),
                Duration::from_secs(1),
            )),
            cfg,
            name_index: RwLock::new(HashMap::new()),
            metrics: Arc::new(MetricsCollector::new()),
        };
        let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| body(&engine)));
        drop(engine);
        server.join().unwrap();
        std::fs::remove_dir_all(dir).unwrap();
        if let Err(error) = result {
            std::panic::resume_unwind(error);
        }
    }

    #[test]
    fn crossnode_import_preserves_geometry_through_memory_clone() {
        crossnode_rpc_case("import", false, |e| {
            let imported = e.import_lvol("memory", "remote-export").unwrap();
            assert_eq!(
                imported.size_bytes,
                4 * BYTES_PER_GIB,
                "import must report actual size"
            );
            let snap = e
                .create_snapshot_from_volume("memory", "memory-src", false)
                .unwrap();
            assert_eq!(snap.size_bytes, 4 * BYTES_PER_GIB);
            let clone = e
                .create_volume_from_snapshot("memory-src", "next-pause")
                .unwrap();
            assert_eq!(clone.size_bytes, 4 * BYTES_PER_GIB);
            let disk = load_index_file(&e.cfg.state_dir).unwrap();
            assert_eq!(
                S3Engine::project_volume("memory", &disk["memory"]).size_bytes,
                4 * BYTES_PER_GIB
            );
        });
    }

    #[test]
    fn crossnode_legacy_zero_geometry_is_repaired_before_snapshot() {
        crossnode_rpc_case("legacy", false, |e| {
            e.name_index.write().unwrap().insert(
                "legacy".into(),
                NameKind::Volume {
                    size_bytes: 0,
                    created_at: "now".into(),
                    activated: None,
                },
            );
            let snap = e
                .create_snapshot_from_volume("legacy", "snap", false)
                .unwrap();
            assert_eq!(snap.size_bytes, 4 * BYTES_PER_GIB);
            assert_eq!(
                e.get_volume_info("legacy").unwrap().size_bytes,
                4 * BYTES_PER_GIB
            );
        });
    }

    #[test]
    fn crossnode_unknown_geometry_does_not_return_zero_sized_success() {
        crossnode_rpc_case("unknown", true, |e| {
            assert!(e.import_lvol("memory", "remote-export").is_err());
            assert!(
                !e.name_index.read().unwrap().contains_key("memory"),
                "failed import must be rolled back"
            );
        });
    }

    #[test]
    fn crossnode_missing_accepted_export_reports_failure() {
        crossnode_rpc_case("status", false, |e| {
            e.name_index.write().unwrap().insert(
                "snap".into(),
                NameKind::Snapshot {
                    origin_volume: "v".into(),
                    size_bytes: BYTES_PER_GIB,
                    created_at: "now".into(),
                    activated: None,
                    export_uuid: "gone-export".into(),
                },
            );
            assert_eq!(e.get_volume_info("snap").unwrap().export_status, "FAILED");
        });
    }

    #[test]
    fn crossnode_transient_status_error_remains_unknown() {
        crossnode_rpc_case("transient", false, |e| {
            e.name_index.write().unwrap().insert(
                "snap".into(),
                NameKind::Snapshot {
                    origin_volume: "v".into(),
                    size_bytes: BYTES_PER_GIB,
                    created_at: "now".into(),
                    activated: None,
                    export_uuid: "accepted".into(),
                },
            );
            assert_eq!(e.get_volume_info("snap").unwrap().export_status, "");
        });
    }

    #[test]
    fn crossnode_legacy_closed_snapshot_has_stable_clone_geometry() {
        crossnode_rpc_case("closed", false, |e| {
            e.name_index.write().unwrap().insert(
                "legacy".into(),
                NameKind::Snapshot {
                    origin_volume: "v".into(),
                    size_bytes: 0,
                    created_at: "now".into(),
                    activated: None,
                    export_uuid: "".into(),
                },
            );
            assert_eq!(
                e.create_volume_from_snapshot("legacy", "next-pause")
                    .unwrap()
                    .size_bytes,
                4 * BYTES_PER_GIB
            );
        });
    }

    #[test]
    fn crossnode_export_absence_during_reattach_remains_unknown() {
        crossnode_rpc_case("loading", false, |e| {
            e.name_index.write().unwrap().insert(
                "snap".into(),
                NameKind::Snapshot {
                    origin_volume: "v".into(),
                    size_bytes: BYTES_PER_GIB,
                    created_at: "now".into(),
                    activated: None,
                    export_uuid: "accepted".into(),
                },
            );
            assert_eq!(e.get_volume_info("snap").unwrap().export_status, "");
        });
    }

    #[test]
    fn crossnode_failed_geometry_rollback_retains_recoverable_import() {
        crossnode_rpc_case("cleanup-fails", true, |e| {
            assert!(e.import_lvol("memory", "remote-export").is_err());
            assert!(e.name_index.read().unwrap().contains_key("memory"));
            let disk = load_index_file(&e.cfg.state_dir).unwrap();
            assert!(matches!(
                &disk["memory"],
                NameKind::Volume {
                    size_bytes: 0,
                    activated: Some(_),
                    ..
                }
            ));
        });
    }

    #[test]
    fn crossnode_malformed_geometry_does_not_persist_zero_sized_imports() {
        for label in ["zero-geometry", "overflow-geometry"] {
            crossnode_rpc_case(label, false, |e| {
                assert!(e.import_lvol("memory", "remote-export").is_err());
                assert!(!e.name_index.read().unwrap().contains_key("memory"));
            });
        }
    }

    #[test]
    fn crossnode_export_reattach_between_queries_is_not_failed() {
        crossnode_rpc_case("reattach-race", false, |e| {
            e.name_index.write().unwrap().insert(
                "snap".into(),
                NameKind::Snapshot {
                    origin_volume: "v".into(),
                    size_bytes: BYTES_PER_GIB,
                    created_at: "now".into(),
                    activated: None,
                    export_uuid: "accepted".into(),
                },
            );
            assert_ne!(e.get_volume_info("snap").unwrap().export_status, "FAILED");
        });
    }

    #[test]
    fn validate_name_rejects_reserved_prefix() {
        assert!(S3Engine::validate_name("__cbc_tmpclone_foo", "volume").is_err());
        assert!(S3Engine::validate_name("normal-name", "volume").is_ok());
    }

    // The retry policy is the whole of the upgrade window's tolerance on the
    // control plane, and it is pure: assert the shape rather than trusting the
    // shift arithmetic.
    #[test]
    fn connect_backoff_doubles_then_holds_at_the_ceiling() {
        let ms: Vec<u64> = (0..8)
            .map(|r| connect_backoff(r).as_millis() as u64)
            .collect();
        assert_eq!(ms, vec![100, 200, 400, 800, 1600, 2000, 2000, 2000]);
        // 62 and 63 are the values that used to truncate the shift to zero;
        // 64 is where the shift amount reaches the bit width. All four are the
        // ceiling, none is a panic or a wrap.
        for r in [62, 63, 64, u32::MAX] {
            assert_eq!(
                connect_backoff(r),
                Duration::from_millis(2000),
                "retries={}",
                r
            );
        }
    }

    // The two halves of the upgrade window's control-plane contract, against a
    // real socket rather than a stub: while the endpoint is down a call waits,
    // and the wait is bounded by the budget.
    #[test]
    fn a_call_retries_a_missing_endpoint_and_stays_within_the_budget() {
        let budget = Duration::from_millis(300);
        let client = JsonRpcClient::new(
            PathBuf::from(format!("/nonexistent/cubecow-{}.sock", std::process::id())),
            Duration::from_millis(100),
            budget,
        );

        let started = Instant::now();
        let err = client
            .call_raw("rcow_get_bdev", &serde_json::json!({}))
            .expect_err("an endpoint that never appears is not an answer");
        let spent = started.elapsed();

        assert!(
            matches!(err, CubecowError::PreconditionFailed(_)),
            "{err:?}"
        );
        // It has to have waited at least one backoff: giving up at once is the
        // behaviour the retry loop exists to replace. And it must not run past
        // the budget, which a caller sizes against the upgrade window.
        assert!(
            spent >= connect_backoff(0) / 2,
            "gave up after {spent:?}: it did not retry at all"
        );
        assert!(
            spent < budget + Duration::from_millis(500),
            "overran the budget: {spent:?}"
        );
    }

    #[test]
    fn a_call_waits_out_a_down_endpoint_and_then_succeeds() {
        use std::io::{BufRead, BufReader};
        use std::os::unix::net::UnixListener;

        let path = std::env::temp_dir().join(format!("cubecow-retry-{}.sock", std::process::id()));
        let _ = std::fs::remove_file(&path);

        // Bound only after the call below is already failing, or the retry this
        // test exists for is never reached.
        let server_path = path.clone();
        let server = std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(150));
            let listener = UnixListener::bind(&server_path).expect("bind");
            let (mut stream, _) = listener.accept().expect("accept");
            let mut reader = BufReader::new(stream.try_clone().expect("clone"));
            let mut line = String::new();
            reader.read_line(&mut line).expect("read the request");
            stream
                .write_all(b"{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"volumes\":[]}}\n")
                .expect("write the response");
            stream.flush().expect("flush");
            let _ = std::fs::remove_file(&server_path);
        });

        let client = JsonRpcClient::new(
            path.clone(),
            Duration::from_millis(500),
            Duration::from_millis(5_000),
        );
        let result = client.call_raw("rcow_get_bdev", &serde_json::json!({}));
        server.join().expect("the server thread");

        assert_eq!(
            result.expect("the call should have retried until the endpoint appeared"),
            serde_json::json!({"volumes": []})
        );
    }

    #[test]
    fn size_bytes_to_gib_round_up_and_strict() {
        let cfg = S3Config {
            socket_path: PathBuf::from("/var/run/s3lvol.sock"),
            state_dir: PathBuf::from("/tmp"),
            rpc_timeout_ms: 1000,
            rpc_connect_budget_ms: 60_000,
            size_policy: "round_up".to_string(),
        };
        let engine = S3Engine {
            cfg: cfg.clone(),
            rpc: Arc::new(JsonRpcClient::new(
                cfg.socket_path.clone(),
                Duration::from_millis(1000),
                Duration::from_millis(cfg.rpc_connect_budget_ms),
            )),
            name_index: RwLock::new(HashMap::new()),
            metrics: Arc::new(MetricsCollector::new()),
        };
        assert_eq!(engine.size_bytes_to_gib(BYTES_PER_GIB).unwrap(), 1);
        assert_eq!(engine.size_bytes_to_gib(BYTES_PER_GIB + 1).unwrap(), 2);
        assert!(engine.size_bytes_to_gib(0).is_err());

        let cfg2 = S3Config {
            size_policy: "strict".to_string(),
            ..cfg
        };
        let engine2 = S3Engine {
            cfg: cfg2.clone(),
            rpc: Arc::new(JsonRpcClient::new(
                cfg2.socket_path.clone(),
                Duration::from_millis(1000),
                Duration::from_millis(cfg2.rpc_connect_budget_ms),
            )),
            name_index: RwLock::new(HashMap::new()),
            metrics: Arc::new(MetricsCollector::new()),
        };
        assert_eq!(engine2.size_bytes_to_gib(2 * BYTES_PER_GIB).unwrap(), 2);
        assert!(engine2.size_bytes_to_gib(BYTES_PER_GIB + 1).is_err());
    }

    #[test]
    fn index_roundtrip() {
        let tmp = std::env::temp_dir().join(format!(
            "cubecow-s3-idx-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&tmp).unwrap();

        let mut idx = HashMap::new();
        idx.insert(
            "vol-a".to_string(),
            NameKind::Volume {
                size_bytes: 21474836480,
                created_at: "2026-08-13T21:00:00+00:00".to_string(),
                activated: None,
            },
        );
        idx.insert(
            "snap-1".to_string(),
            NameKind::Snapshot {
                origin_volume: "vol-a".to_string(),
                size_bytes: 21474836480,
                created_at: "2026-08-13T21:05:00+00:00".to_string(),
                activated: None,
                export_uuid: String::new(),
            },
        );
        persist_index(&tmp, &idx).unwrap();

        let reloaded = load_index_file(&tmp).unwrap();
        assert_eq!(reloaded.len(), 2);
        assert!(matches!(
            reloaded.get("vol-a"),
            Some(NameKind::Volume { .. })
        ));
        assert!(matches!(
            reloaded.get("snap-1"),
            Some(NameKind::Snapshot { .. })
        ));

        let _ = std::fs::remove_dir_all(&tmp);
    }

    #[test]
    fn map_rpc_error_classifies_common_messages() {
        assert!(matches!(
            map_rpc_error("lvol already exists: vol-a"),
            CubecowError::AlreadyExists(_)
        ));
        assert!(matches!(
            map_rpc_error("lvol not found: vol-b"),
            CubecowError::NotFound(_)
        ));
        assert!(matches!(
            map_rpc_error("something else went wrong"),
            CubecowError::PreconditionFailed(_)
        ));
    }

    #[test]
    fn parse_snapshot_status_handles_all_shapes() {
        // Happy path: DONE + deletable YES.
        let (status, deletable) =
            parse_snapshot_status(r#"{"export_status":"DONE","deletable":"YES"}"#).unwrap();
        assert_eq!(status, "DONE");
        assert_eq!(deletable, Some(true));

        // INPROGRESS + NO.
        let (status, deletable) =
            parse_snapshot_status(r#"{"export_status":"INPROGRESS","deletable":"NO"}"#).unwrap();
        assert_eq!(status, "INPROGRESS");
        assert_eq!(deletable, Some(false));

        // Unknown deletable value → None; unknown status stays as-is.
        let (status, deletable) =
            parse_snapshot_status(r#"{"export_status":"WAT","deletable":"maybe"}"#).unwrap();
        assert_eq!(status, "WAT");
        assert_eq!(deletable, None);

        // Missing fields → empty status + None.
        let (status, deletable) = parse_snapshot_status(r#"{}"#).unwrap();
        assert_eq!(status, "");
        assert_eq!(deletable, None);

        // Malformed JSON → error.
        assert!(parse_snapshot_status("not-json").is_err());
    }

    #[test]
    fn activate_returns_not_found_when_name_disappears_during_rpc() {
        use std::io::{BufRead, BufReader};
        use std::os::unix::net::UnixListener;
        use std::panic::AssertUnwindSafe;

        use crate::engine::Engine;

        let dir = PathBuf::from(format!("/tmp/cubecow-act-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let sock = dir.join("s.sock");

        let cfg = S3Config {
            socket_path: sock.clone(),
            state_dir: dir.clone(),
            rpc_timeout_ms: 2_000,
            rpc_connect_budget_ms: 2_000,
            size_policy: "round_up".to_string(),
        };
        let engine = Arc::new(S3Engine {
            cfg: cfg.clone(),
            rpc: Arc::new(JsonRpcClient::new(
                cfg.socket_path.clone(),
                Duration::from_millis(cfg.rpc_timeout_ms),
                Duration::from_millis(cfg.rpc_connect_budget_ms),
            )),
            name_index: RwLock::new(HashMap::new()),
            metrics: Arc::new(MetricsCollector::new()),
        });
        engine.name_index.write().unwrap().insert(
            "vol".into(),
            NameKind::Volume {
                size_bytes: BYTES_PER_GIB,
                created_at: "2026-10-19T00:00:00+00:00".into(),
                activated: None,
            },
        );

        let eng = Arc::clone(&engine);
        let (ready_tx, ready_rx) = std::sync::mpsc::channel();
        // Reports, for each detach request, whether activate still held the
        // write guard when it arrived.
        let (detach_tx, detach_rx) = std::sync::mpsc::channel();
        let server = std::thread::spawn(move || {
            let listener = UnixListener::bind(&sock).expect("bind");
            ready_tx.send(()).ok();
            let (mut stream, _) = listener.accept().expect("accept");
            // Never block forever if the client stops sending requests.
            stream
                .set_read_timeout(Some(Duration::from_secs(5)))
                .expect("set read timeout");
            let mut reader = BufReader::new(stream.try_clone().expect("clone"));
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).unwrap_or(0) == 0 {
                    break;
                }
                let req: serde_json::Value =
                    serde_json::from_str(line.trim()).unwrap_or(serde_json::json!({}));
                let id = req.get("id").cloned().unwrap_or(serde_json::json!(0));
                let method = req.get("method").and_then(|m| m.as_str()).unwrap_or("");
                if method == "rcow_active_bdev" || method == "rcow_get_bdev" {
                    eng.name_index.write().unwrap().remove("vol");
                }
                let nested = r#"{"device_name":"vol","uuid":"u","nqn":"nqn","subsys":1,"nsid":1,"device_path":"/dev/nvme0n1"}"#;
                if method == "rcow_deactive_bdev" {
                    detach_tx.send(eng.name_index.try_write().is_err()).ok();
                }
                let resp = if method == "rcow_deactive_bdev" {
                    serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {"bool_value": true}
                    })
                } else {
                    serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {"string_value": nested}
                    })
                };
                let mut body = serde_json::to_vec(&resp).unwrap();
                body.push(b'\n');
                stream.write_all(&body).unwrap();
                stream.flush().unwrap();
                if method == "rcow_deactive_bdev" {
                    break;
                }
            }
        });
        ready_rx.recv().unwrap();

        let activated =
            std::panic::catch_unwind(AssertUnwindSafe(|| engine.activate_volume("vol")));
        let activated = activated.expect("activate must not panic");
        assert!(
            matches!(activated, Err(CubecowError::NotFound(_))),
            "{activated:?}"
        );
        assert!(
            engine.name_index.read().is_ok(),
            "name_index must stay usable"
        );
        let guard_held = detach_rx
            .recv_timeout(Duration::from_secs(5))
            .expect("activate must detach the bdev it attached");
        assert!(guard_held, "detach must run under the write guard");

        let deactivated =
            std::panic::catch_unwind(AssertUnwindSafe(|| engine.deactivate_volume("vol")));
        let deactivated = deactivated.expect("deactivate must not panic");
        assert!(matches!(deactivated, Err(CubecowError::NotFound(_))));

        server.join().expect("server thread");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn snapshot_delete_accepts_deferred_and_retries_unacknowledged_busy() {
        use crate::engine::Engine;
        use std::io::{BufRead, BufReader};
        use std::os::unix::net::UnixListener;

        for initially_busy in [false, true] {
            let dir = std::env::temp_dir().join(format!("cc-delete-{}", uuid::Uuid::new_v4()));
            std::fs::create_dir_all(&dir).unwrap();
            let sock = dir.join("rpc");
            let listener = UnixListener::bind(&sock).unwrap();
            let cfg = S3Config {
                socket_path: sock.clone(),
                state_dir: dir.clone(),
                rpc_timeout_ms: 2_000,
                rpc_connect_budget_ms: 2_000,
                size_policy: "round_up".into(),
            };
            let engine = S3Engine {
                rpc: Arc::new(JsonRpcClient::new(
                    sock,
                    Duration::from_secs(2),
                    Duration::from_secs(2),
                )),
                cfg,
                name_index: RwLock::new(HashMap::new()),
                metrics: Arc::new(MetricsCollector::new()),
            };
            engine.name_index.write().unwrap().insert(
                "source".into(),
                NameKind::Snapshot {
                    origin_volume: "origin".into(),
                    size_bytes: BYTES_PER_GIB,
                    created_at: "2026-11-13T00:00:00Z".into(),
                    activated: None,
                    export_uuid: String::new(),
                },
            );
            engine.persist(&engine.name_index.read().unwrap()).unwrap();
            let server = std::thread::spawn(move || {
                let (mut stream, _) = listener.accept().unwrap();
                stream
                    .set_read_timeout(Some(Duration::from_secs(5)))
                    .unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                for attempt in 0..if initially_busy { 2 } else { 1 } {
                    for method in ["rcow_deactive_bdev", "rcow_delete_lvol"] {
                        let mut line = String::new();
                        reader.read_line(&mut line).unwrap();
                        let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                        assert_eq!(request["method"], method);
                        let mut reply = serde_json::json!({"jsonrpc":"2.0", "id":request["id"]});
                        if initially_busy && attempt == 0 && method == "rcow_delete_lvol" {
                            reply["error"] =
                                serde_json::json!({"code":-16, "message":"snapshot busy"});
                        } else {
                            reply["result"] = serde_json::json!({"bool_value":true, "deferred":method == "rcow_delete_lvol"});
                        }
                        writeln!(stream, "{reply}").unwrap();
                        stream.flush().unwrap();
                    }
                }
            });
            if initially_busy {
                assert!(matches!(
                    engine.delete_snapshot("source"),
                    Err(CubecowError::PreconditionFailed(_))
                ));
                assert!(engine.name_index.read().unwrap().contains_key("source"));
                assert!(load_index_file(&dir).unwrap().contains_key("source"));
            }
            engine.delete_snapshot("source").unwrap();
            assert!(!engine.name_index.read().unwrap().contains_key("source"));
            assert!(!load_index_file(&dir).unwrap().contains_key("source"));
            server.join().unwrap();
            std::fs::remove_dir_all(dir).unwrap();
        }
    }

    #[test]
    fn create_volume_recreates_orphan_lvol_on_already_exists_without_adopting() {
        use crate::engine::Engine;
        use std::io::{BufRead, BufReader};
        use std::os::unix::net::UnixListener;

        let dir = std::env::temp_dir().join(format!("cc-create-recreate-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&dir).unwrap();
        let sock = dir.join("rpc");
        let listener = UnixListener::bind(&sock).unwrap();
        let cfg = S3Config {
            socket_path: sock.clone(),
            state_dir: dir.clone(),
            rpc_timeout_ms: 2_000,
            rpc_connect_budget_ms: 2_000,
            size_policy: "round_up".into(),
        };
        let engine = S3Engine {
            rpc: Arc::new(JsonRpcClient::new(
                sock,
                Duration::from_secs(2),
                Duration::from_secs(2),
            )),
            cfg,
            name_index: RwLock::new(HashMap::new()),
            metrics: Arc::new(MetricsCollector::new()),
        };

        let server = std::thread::spawn(move || {
            let mut methods = Vec::new();
            let mut create_calls = 0usize;
            let (mut stream, _) = listener.accept().unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(5)))
                .unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).unwrap_or(0) == 0 {
                    break;
                }
                let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                let method = request["method"].as_str().unwrap_or("").to_string();
                methods.push(method.clone());
                let reply = match method.as_str() {
                    "rcow_create_lvol" if create_calls == 0 => {
                        create_calls += 1;
                        serde_json::json!({
                            "jsonrpc": "2.0",
                            "id": request["id"],
                            "error": {"code": -17, "message": "lvol already exists"},
                        })
                    }
                    "rcow_create_lvol" => {
                        create_calls += 1;
                        serde_json::json!({
                            "jsonrpc": "2.0",
                            "id": request["id"],
                            "result": "uuid-fresh",
                        })
                    }
                    "rcow_deactive_bdev" | "rcow_delete_lvol" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": request["id"],
                        "result": true,
                    }),
                    "rcow_active_bdev" | "rcow_get_bdev" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": request["id"],
                        "result": {
                            "string_value": r#"{"device_name":"orphan-vol","uuid":"u","nqn":"nqn.test","subsys":1,"nsid":1,"device_path":"/dev/nvme0n1"}"#,
                        },
                    }),
                    _ => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": request["id"],
                        "result": true,
                    }),
                };
                writeln!(stream, "{reply}").unwrap();
                stream.flush().unwrap();
            }
            methods
        });

        let vol = engine.create_volume("orphan-vol", BYTES_PER_GIB).unwrap();
        assert_eq!(vol.name, "orphan-vol");
        assert_eq!(vol.device_path, "/dev/nvme0n1");
        assert!(engine.name_index.read().unwrap().contains_key("orphan-vol"));
        assert!(load_index_file(&dir).unwrap().contains_key("orphan-vol"));

        drop(engine);
        let methods = server.join().unwrap();
        assert_eq!(
            methods,
            vec![
                "rcow_create_lvol".to_string(),
                "rcow_deactive_bdev".to_string(),
                "rcow_delete_lvol".to_string(),
                "rcow_create_lvol".to_string(),
                "rcow_active_bdev".to_string(),
                "rcow_get_bdev".to_string(),
            ]
        );
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn create_volume_fails_cleanly_when_orphan_lvol_cannot_be_deleted() {
        use crate::engine::Engine;
        use std::io::{BufRead, BufReader};
        use std::os::unix::net::UnixListener;

        let dir = std::env::temp_dir().join(format!("cc-create-dup-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&dir).unwrap();
        let sock = dir.join("rpc");
        let listener = UnixListener::bind(&sock).unwrap();
        let cfg = S3Config {
            socket_path: sock.clone(),
            state_dir: dir.clone(),
            rpc_timeout_ms: 2_000,
            rpc_connect_budget_ms: 2_000,
            size_policy: "round_up".into(),
        };
        let engine = S3Engine {
            rpc: Arc::new(JsonRpcClient::new(
                sock,
                Duration::from_secs(2),
                Duration::from_secs(2),
            )),
            cfg,
            name_index: RwLock::new(HashMap::new()),
            metrics: Arc::new(MetricsCollector::new()),
        };

        let server = std::thread::spawn(move || {
            let mut methods = Vec::new();
            let (mut stream, _) = listener.accept().unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(5)))
                .unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            loop {
                let mut line = String::new();
                if reader.read_line(&mut line).unwrap_or(0) == 0 {
                    break;
                }
                let request: serde_json::Value = serde_json::from_str(&line).unwrap();
                let method = request["method"].as_str().unwrap_or("").to_string();
                methods.push(method.clone());
                let reply = match method.as_str() {
                    "rcow_create_lvol" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": request["id"],
                        "error": {"code": -17, "message": "lvol already exists"},
                    }),
                    "rcow_deactive_bdev" => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": request["id"],
                        "result": true,
                    }),
                    _ => serde_json::json!({
                        "jsonrpc": "2.0",
                        "id": request["id"],
                        "error": {"code": -16, "message": "device or resource busy"},
                    }),
                };
                writeln!(stream, "{reply}").unwrap();
                stream.flush().unwrap();
            }
            methods
        });

        let res = engine.create_volume("orphan-vol", BYTES_PER_GIB);
        match res {
            Err(CubecowError::AlreadyExists(msg)) => {
                assert!(
                    msg.contains("orphan-vol"),
                    "error message should name orphan lvol, got: {msg}"
                );
            }
            other => panic!("expected AlreadyExists naming orphan lvol, got {other:?}"),
        }
        assert!(!engine.name_index.read().unwrap().contains_key("orphan-vol"));
        assert!(!load_index_file(&dir).unwrap().contains_key("orphan-vol"));

        drop(engine);
        let methods = server.join().unwrap();
        assert_eq!(
            methods,
            vec![
                "rcow_create_lvol".to_string(),
                "rcow_deactive_bdev".to_string(),
                "rcow_delete_lvol".to_string(),
            ]
        );
        std::fs::remove_dir_all(dir).unwrap();
    }
}
