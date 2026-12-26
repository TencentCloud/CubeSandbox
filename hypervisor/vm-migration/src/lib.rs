// Copyright © 2019 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause
//

use crate::protocol::MemoryRangeTable;
use anyhow::anyhow;
use serde::{Deserialize, Serialize};
use thiserror::Error;

pub mod protocol;

#[derive(Error, Debug)]
pub enum MigratableError {
    #[error("Failed to pause migratable component: {0}")]
    Pause(#[source] anyhow::Error),

    #[error("Failed to resume migratable component: {0}")]
    Resume(#[source] anyhow::Error),

    #[error("Failed to snapshot migratable component: {0}")]
    Snapshot(#[source] anyhow::Error),

    #[error("Failed to restore migratable component: {0}")]
    Restore(#[source] anyhow::Error),

    #[error("Failed to send migratable component snapshot: {0}")]
    MigrateSend(#[source] anyhow::Error),

    #[error("Failed to receive migratable component snapshot: {0}")]
    MigrateReceive(#[source] anyhow::Error),

    #[error("Socket error: {0}")]
    MigrateSocket(#[source] std::io::Error),

    #[error("Failed to start migration for migratable component: {0}")]
    StartDirtyLog(#[source] anyhow::Error),

    #[error("Failed to stop migration for migratable component: {0}")]
    StopDirtyLog(#[source] anyhow::Error),

    #[error("Failed to retrieve dirty ranges for migratable component: {0}")]
    DirtyLog(#[source] anyhow::Error),

    #[error("Failed to start migration for migratable component: {0}")]
    StartMigration(#[source] anyhow::Error),

    #[error("Failed to complete migration for migratable component: {0}")]
    CompleteMigration(#[source] anyhow::Error),
}

/// A Pausable component can be paused and resumed.
pub trait Pausable {
    /// Pause the component.
    fn pause(&mut self) -> std::result::Result<(), MigratableError> {
        Ok(())
    }

    /// Resume the component.
    fn resume(&mut self) -> std::result::Result<(), MigratableError> {
        Ok(())
    }
}

/// A Snapshottable component snapshot section.
/// Migratable component can split their migration snapshot into
/// separate sections.
/// Splitting a component migration data into different sections
/// allows for easier and forward compatible extensions.
#[derive(Clone, Default, Deserialize, Serialize)]
pub struct SnapshotDataSection {
    /// The section id.
    pub id: String,

    /// The section serialized snapshot.
    pub snapshot: String,
}

impl SnapshotDataSection {
    /// Generate the state data from the snapshot data
    pub fn to_state<'a, T>(&'a self) -> Result<T, MigratableError>
    where
        T: Deserialize<'a>,
    {
        serde_json::from_str(&self.snapshot).map_err(|e| {
            MigratableError::Restore(anyhow!("Error deserialising: {} {}", self.id, e))
        })
    }

    /// Create from state that can be serialized
    pub fn new_from_state<T>(id: &str, state: &T) -> Result<Self, MigratableError>
    where
        T: Serialize,
    {
        let snapshot = serde_json::to_string(state)
            .map_err(|e| MigratableError::Snapshot(anyhow!("Error serialising: {} {}", id, e)))?;

        let snapshot_data = SnapshotDataSection {
            id: format!("{}-section", id),
            snapshot,
        };

        Ok(snapshot_data)
    }
}

/// The type of snapshot to create
#[derive(Clone, Copy, Deserialize, Serialize, Debug, PartialEq, Eq, Default)]
#[serde(rename_all = "lowercase")]
pub enum SnapshotType {
    /// Full snapshot - saves complete VM memory
    #[default]
    Full,
    /// Sparse full snapshot - captures a full standalone snapshot without a base
    /// image by scanning residency/backing data and skipping large zero holes.
    ///
    /// Precondition: the destination file or external `memory_vol_url` target
    /// must be freshly created / zero-initialized because skipped zero ranges
    /// are not overwritten.
    #[serde(rename = "sparse-full")]
    SparseFull,
    /// Incremental snapshot - only saves CoW anonymous pages, classified from
    /// pagemap bit 61 (`PM_FILE`)
    Incremental,
    /// Soft-dirty snapshot - only saves pages written since the previous
    /// soft-dirty snapshot (true delta), via /proc/self/clear_refs +
    /// /proc/self/pagemap bit 55. Requires CONFIG_MEM_SOFT_DIRTY=y; on
    /// kernels without this support the runtime silently falls back to the
    /// `Incremental` (pagemap_anon) path.
    #[serde(rename = "soft-dirty")]
    SoftDirty,
}

impl std::fmt::Display for SnapshotType {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            SnapshotType::Full => write!(f, "full"),
            SnapshotType::SparseFull => write!(f, "sparse-full"),
            SnapshotType::Incremental => write!(f, "incremental"),
            SnapshotType::SoftDirty => write!(f, "soft-dirty"),
        }
    }
}

impl std::str::FromStr for SnapshotType {
    type Err = String;

    fn from_str(s: &str) -> std::result::Result<Self, Self::Err> {
        match s.to_lowercase().as_str() {
            "full" => Ok(SnapshotType::Full),
            "sparse-full" => Ok(SnapshotType::SparseFull),
            "incremental" => Ok(SnapshotType::Incremental),
            "soft-dirty" => Ok(SnapshotType::SoftDirty),
            _ => Err(format!(
                "Invalid snapshot type: '{}'. Valid values are 'full', 'sparse-full', 'incremental' or 'soft-dirty'",
                s
            )),
        }
    }
}

/// A memory capture strategy, independent of the snapshot's restore format.
#[derive(Clone, Copy, Deserialize, Serialize, Debug, PartialEq, Eq)]
pub enum SnapshotCaptureStrategy {
    /// Capture a full memory image by updating a pre-seeded destination.
    #[serde(rename = "content-rebase-v1")]
    ContentRebaseV1,
}

/// Metadata associated with a snapshot
#[derive(Clone, Default, Deserialize, Serialize)]
pub struct SnapshotMetadata {
    /// The type of snapshot
    #[serde(default)]
    pub snapshot_type: SnapshotType,
}

/// Configuration for creating a snapshot
#[derive(Clone, serde::Deserialize, serde::Serialize, Debug)]
pub struct SnapshotConfig {
    /// The snapshot destination URL
    pub destination_url: String,
    /// The type of snapshot to create (full or incremental)
    #[serde(default)]
    pub snapshot_type: SnapshotType,
    /// Optional writer strategy for a full memory capture; not persisted in
    /// `SnapshotMetadata` or needed on restore.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capture_strategy: Option<SnapshotCaptureStrategy>,
    /// Optional existing memory blob path for storing memory range data on a
    /// separate volume.
    /// Accepts either an absolute path like `/dev/vdb` or a `file:///dev/vdb`
    /// URL. Other JSON data (config, state) is still saved to destination_url.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory_vol_url: Option<String>,
    /// When false the snapshot is config-only: the VM configuration is
    /// serialized but no state or memory is written. Used by filesystem-only
    /// snapshots, which keep the guest running and capture only the disk.
    ///
    /// `serde(default)` only covers deserialization, so `Default` is written
    /// by hand below; deriving it would make config-only the default for every
    /// `..Default::default()` literal.
    #[serde(default = "default_include_memory")]
    pub include_memory: bool,
}

fn default_include_memory() -> bool {
    true
}

impl Default for SnapshotConfig {
    fn default() -> Self {
        Self {
            destination_url: String::new(),
            snapshot_type: SnapshotType::default(),
            capture_strategy: None,
            memory_vol_url: None,
            include_memory: true,
        }
    }
}

/// A Snapshottable component's snapshot is a tree of snapshots, where leafs
/// contain the snapshot data. Nodes of this tree track all their children
/// through the snapshots field, which is basically their sub-components.
/// Leaves will typically have an empty snapshots map, while nodes usually
/// carry an empty snapshot_data.
///
/// For example, a device manager snapshot is the composition of all its
/// devices snapshots. The device manager Snapshot would have no snapshot_data
/// but one Snapshot child per tracked device. Then each device's Snapshot
/// would carry an empty snapshots map but a map of SnapshotDataSection, i.e.
/// the actual device snapshot data.
#[derive(Clone, Default, Deserialize, Serialize)]
pub struct Snapshot {
    /// The Snapshottable component id.
    pub id: String,

    /// The Snapshottable component snapshots.
    pub snapshots: std::collections::BTreeMap<String, Box<Snapshot>>,

    /// The Snapshottable component's snapshot data.
    /// A map of snapshot sections, indexed by the section ids.
    pub snapshot_data: std::collections::HashMap<String, SnapshotDataSection>,

    /// Optional metadata about the snapshot (e.g. snapshot type).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub metadata: Option<SnapshotMetadata>,
}

impl Snapshot {
    /// Create an empty Snapshot.
    pub fn new(id: &str) -> Self {
        Snapshot {
            id: id.to_string(),
            ..Default::default()
        }
    }

    /// Create from state that can be serialized
    pub fn new_from_state<T>(id: &str, state: &T) -> Result<Self, MigratableError>
    where
        T: Serialize,
    {
        let mut snapshot_data = Snapshot::new(id);
        snapshot_data.add_data_section(SnapshotDataSection::new_from_state(id, state)?);

        Ok(snapshot_data)
    }

    /// Add a sub-component's Snapshot to the Snapshot.
    pub fn add_snapshot(&mut self, snapshot: Snapshot) {
        self.snapshots
            .insert(snapshot.id.clone(), Box::new(snapshot));
    }

    /// Add a SnapshotDatasection to the component snapshot data.
    pub fn add_data_section(&mut self, section: SnapshotDataSection) {
        self.snapshot_data.insert(section.id.clone(), section);
    }

    /// Generate the state data from the snapshot
    pub fn to_state<'a, T>(&'a self, id: &str) -> Result<T, MigratableError>
    where
        T: Deserialize<'a>,
    {
        self.snapshot_data
            .get(&format!("{}-section", id))
            .ok_or_else(|| MigratableError::Restore(anyhow!("Missing section for {}", id)))?
            .to_state()
    }
}

pub fn snapshot_from_id(snapshot: Option<&Snapshot>, id: &str) -> Option<Snapshot> {
    snapshot.and_then(|s| s.snapshots.get(id).map(|s| *s.clone()))
}

pub fn state_from_id<'a, T>(s: Option<&'a Snapshot>, id: &str) -> Result<Option<T>, MigratableError>
where
    T: Deserialize<'a>,
{
    if let Some(s) = s.as_ref() {
        s.snapshots.get(id).map(|s| s.to_state(id)).transpose()
    } else {
        Ok(None)
    }
}

/// A snapshottable component can be snapshotted.
pub trait Snapshottable: Pausable {
    /// The snapshottable component id.
    fn id(&self) -> String {
        String::new()
    }

    /// Take a component snapshot.
    fn snapshot(&mut self) -> std::result::Result<Snapshot, MigratableError> {
        Ok(Snapshot::new(""))
    }

    /// Restore a component from its snapshot.
    fn restore(&mut self, _snapshot: Snapshot) -> std::result::Result<(), MigratableError> {
        Ok(())
    }
}

/// A transportable component can be sent or receive to a specific URL.
///
/// This trait is meant to be used for component that have custom
/// transport handlers.
pub trait Transportable: Pausable + Snapshottable {
    /// Send a component snapshot.
    ///
    /// # Arguments
    ///
    /// * `snapshot` - The migratable component snapshot to send.
    /// * `config` - The snapshot configuration containing destination URL and snapshot type.
    fn send(
        &self,
        _snapshot: &Snapshot,
        _config: &SnapshotConfig,
    ) -> std::result::Result<(), MigratableError> {
        Ok(())
    }

    /// Receive a component snapshot.
    ///
    /// # Arguments
    ///
    /// * `source_url` - The source URL to fetch the snapshot from. This could be an HTTP
    ///                  endpoint, a TCP address or a local file.
    fn recv(&self, _source_url: &str) -> std::result::Result<Snapshot, MigratableError> {
        Ok(Snapshot::new(""))
    }
}

/// Trait to be implemented by any component (device, CPU, RAM, etc) that
/// can be migrated.
/// All migratable components are paused before being snapshotted, and then
/// eventually resumed. Thus any Migratable component must be both Pausable
/// and Snapshottable.
/// Moreover a migratable component can be transported to a remote or local
/// destination and thus must be Transportable.
pub trait Migratable: Send + Pausable + Snapshottable + Transportable {
    fn start_dirty_log(&mut self) -> std::result::Result<(), MigratableError> {
        Ok(())
    }

    fn stop_dirty_log(&mut self) -> std::result::Result<(), MigratableError> {
        Ok(())
    }

    fn dirty_log(&mut self) -> std::result::Result<MemoryRangeTable, MigratableError> {
        Ok(MemoryRangeTable::default())
    }

    fn start_migration(&mut self) -> std::result::Result<(), MigratableError> {
        Ok(())
    }

    fn complete_migration(&mut self) -> std::result::Result<(), MigratableError> {
        Ok(())
    }
}

#[cfg(test)]
mod snapshot_config_tests {
    use super::*;

    #[test]
    fn default_snapshot_config_includes_memory() {
        // Deriving Default would make every `..Default::default()` literal a
        // config-only snapshot, silently dropping guest memory.
        assert!(SnapshotConfig::default().include_memory);
        assert_eq!(SnapshotConfig::default().capture_strategy, None);
    }

    #[test]
    fn snapshot_capture_strategy_roundtrips_and_defaults_to_absent() {
        let mut config: SnapshotConfig =
            serde_json::from_str(r#"{"destination_url":"file:///tmp/snap"}"#).unwrap();
        assert_eq!(config.capture_strategy, None);
        let legacy = serde_json::to_value(&config).unwrap();
        assert!(legacy.get("capture_strategy").is_none());

        config.capture_strategy = Some(SnapshotCaptureStrategy::ContentRebaseV1);
        let wire = serde_json::to_value(&config).unwrap();
        assert_eq!(wire["capture_strategy"], "content-rebase-v1");
        assert_eq!(wire["snapshot_type"], "full");
        let decoded: SnapshotConfig = serde_json::from_value(wire).unwrap();
        assert_eq!(decoded.capture_strategy, config.capture_strategy);
        assert_eq!(decoded.snapshot_type, SnapshotType::Full);
    }

    #[test]
    fn snapshot_config_rejects_unknown_capture_strategy() {
        let raw =
            r#"{"destination_url":"file:///tmp/snap","capture_strategy":"content-rebase-v2"}"#;
        assert!(serde_json::from_str::<SnapshotConfig>(raw).is_err());
    }

    #[test]
    fn legacy_payload_without_include_memory_includes_memory() {
        let config: SnapshotConfig =
            serde_json::from_str(r#"{"destination_url":"file:///tmp/snap"}"#).unwrap();
        assert!(config.include_memory);
    }

    #[test]
    fn config_only_payload_is_honoured() {
        let config: SnapshotConfig = serde_json::from_str(
            r#"{"destination_url":"file:///tmp/snap","include_memory":false}"#,
        )
        .unwrap();
        assert!(!config.include_memory);
    }

    #[test]
    fn snapshot_type_sparse_full_display_fromstr_and_serde_roundtrip() {
        use std::str::FromStr;

        assert_eq!(SnapshotType::SparseFull.to_string(), "sparse-full");
        assert_eq!(
            SnapshotType::from_str("sparse-full").unwrap(),
            SnapshotType::SparseFull
        );
        assert_eq!(
            SnapshotType::from_str("SPARSE-FULL").unwrap(),
            SnapshotType::SparseFull
        );

        let json = serde_json::to_string(&SnapshotType::SparseFull).unwrap();
        assert_eq!(json, r#""sparse-full""#);
        let parsed: SnapshotType = serde_json::from_str(&json).unwrap();
        assert_eq!(parsed, SnapshotType::SparseFull);

        let cfg: SnapshotConfig = serde_json::from_str(
            r#"{"destination_url":"file:///tmp/snap","snapshot_type":"sparse-full"}"#,
        )
        .unwrap();
        assert_eq!(cfg.snapshot_type, SnapshotType::SparseFull);
    }
}
