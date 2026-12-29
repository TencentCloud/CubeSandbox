// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Fork-based snapshot transaction state and operations, exposed through the
// ShimExt `SnapshotPause` / `Snapshot` / `SnapshotResume` / `SnapshotRenew`
// RPCs. The legacy Task.Update snapshot path keeps its own SnapshotFreezeState
// and is intentionally not shared with this state machine.

use std::fs as stdfs;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, Instant};

use cube_hypervisor::SnapshotType;
use tokio::sync::Mutex;

use super::{SandBox, SNAPSHOT_RECOVERY_ATTEMPTS, SNAPSHOT_RECOVERY_INTERVAL};
use crate::common::CResult;
use crate::hypervisor::cube_hypervisor as CH;
use crate::{errf, warnf};

const FORK_SNAPSHOT_LEASE_SECS: u64 = 300;
const FORK_SNAPSHOT_RENEW_SECS: u64 = 30;

/// State of a fork-based snapshot transaction. The transaction is driven by
/// Cubelet as three steps (`SnapshotPause` -> `Snapshot` -> `SnapshotResume`)
/// and may receive `SnapshotRenew` heartbeats in between:
///
/// ```text
/// SnapshotPause:  Idle -> Paused
/// Snapshot:       Paused -> Issuing -> Dumping
///                 Issuing: VMM VmSnapshot is in flight (pause -> serialize ->
///                          fork); Resume is not allowed to run concurrently.
///                 Dumping: VmSnapshot returned Ok and the forked child is
///                          still writing the memory image. Resume is allowed:
///                          it marks paused=false and resumes the VM while the
///                          child keeps dumping.
/// dump event:     Dumping{paused=true}  -> Paused (still paused for Resume)
///                 Dumping{paused=false} -> Idle
/// SnapshotResume: Paused -> Idle; Dumping{paused=true} -> Dumping{paused=false}
/// ```
pub(crate) enum ForkSnapshotState {
    Idle,
    Paused {
        id: String,
        deadline: Instant,
    },
    Issuing {
        id: String,
        deadline: Instant,
    },
    Dumping {
        id: String,
        deadline: Instant,
        paused: bool,
    },
    Expired {
        id: String,
    },
}

impl SandBox {
    /// True while a fork-based snapshot transaction owns the guest.
    pub async fn fork_snapshot_active(&self) -> bool {
        matches!(
            &*self.fork_snapshot.lock().await,
            ForkSnapshotState::Paused { .. }
                | ForkSnapshotState::Issuing { .. }
                | ForkSnapshotState::Dumping { .. }
        )
    }

    /// Freeze the VM and arm the fork snapshot lease.
    pub async fn fork_snapshot_pause(&mut self, snapshot_id: &str) -> CResult<()> {
        if snapshot_id.is_empty() {
            return Err("snapshot id is required".into());
        }
        if !self.normal().await {
            return Err("sandbox is not available for snapshot capture".into());
        }
        if self.snapshot_is_frozen().await {
            return Err("snapshot is already in progress".into());
        }
        let ch = self.ch.as_ref().ok_or("hypervisor is unavailable")?.clone();
        {
            let mut st = self.fork_snapshot.lock().await;
            if !matches!(&*st, ForkSnapshotState::Idle) {
                return Err("snapshot is already in progress".into());
            }
            *st = ForkSnapshotState::Paused {
                id: snapshot_id.to_string(),
                deadline: Instant::now() + Duration::from_secs(FORK_SNAPSHOT_LEASE_SECS),
            };
        }
        self.arm_fork_snapshot_recovery(snapshot_id, ch.clone());
        if let Err(e) = ch.lock().await.pause_vm().await {
            let mut st = self.fork_snapshot.lock().await;
            let reset = matches!(&*st, ForkSnapshotState::Paused { id, .. } if id == snapshot_id);
            if reset {
                *st = ForkSnapshotState::Idle;
            }
            return Err(e);
        }
        Ok(())
    }

    /// Start the fork-based memory dump for a snapshot paused by
    /// [Self::fork_snapshot_pause]. Returns the receiver for the VMM terminal
    /// event; the caller waits on it without holding any lock and then calls
    /// [Self::fork_snapshot_finish].
    pub async fn fork_snapshot_begin(
        &mut self,
        snapshot_id: &str,
        spec_dir: &str,
        memory_vol_url: Option<String>,
        snapshot_type: SnapshotType,
    ) -> CResult<std::sync::mpsc::Receiver<CH::NotifyEvent>> {
        if snapshot_id.is_empty() || !std::path::Path::new(spec_dir).is_absolute() {
            return Err("snapshot id and absolute destination are required".into());
        }
        if self.snapshot_is_frozen().await {
            return Err("snapshot is already in progress".into());
        }
        let ch = self.ch.as_ref().ok_or("hypervisor is unavailable")?.clone();
        {
            let mut st = self.fork_snapshot.lock().await;
            let next = match &*st {
                ForkSnapshotState::Paused { id, deadline } if id == snapshot_id => {
                    ForkSnapshotState::Issuing {
                        id: id.clone(),
                        deadline: *deadline,
                    }
                }
                ForkSnapshotState::Paused { .. } => {
                    return Err("snapshot is paused for a different snapshot id".into());
                }
                ForkSnapshotState::Issuing { .. } | ForkSnapshotState::Dumping { .. } => {
                    return Err("snapshot is already in progress".into());
                }
                ForkSnapshotState::Expired { .. } => {
                    return Err(
                        "snapshot freeze lease expired; the shim released the sandbox itself"
                            .into(),
                    );
                }
                ForkSnapshotState::Idle => {
                    return Err("snapshot has not been paused".into());
                }
            };
            *st = next;
        }

        let mut snapshot_dir = PathBuf::from(spec_dir);
        snapshot_dir.push("snapshot");
        let destination_url = format!("file://{}", snapshot_dir.display());
        if let Err(e) = stdfs::create_dir_all(&snapshot_dir) {
            let mut st = self.fork_snapshot.lock().await;
            let restore = match &*st {
                ForkSnapshotState::Issuing { id, deadline } if id == snapshot_id => {
                    Some(ForkSnapshotState::Paused {
                        id: id.clone(),
                        deadline: *deadline,
                    })
                }
                _ => None,
            };
            if let Some(next) = restore {
                *st = next;
            }
            return Err(format!("create snapshot dir failed: {e}").into());
        }

        let result = ch
            .lock()
            .await
            .snapshot_vm_fork(&destination_url, memory_vol_url, snapshot_type, true)
            .await;
        match result {
            Ok(rx) => {
                let mut st = self.fork_snapshot.lock().await;
                let next = match &*st {
                    ForkSnapshotState::Issuing { id, deadline } if id == snapshot_id => {
                        Some(ForkSnapshotState::Dumping {
                            id: snapshot_id.to_string(),
                            deadline: *deadline,
                            paused: true,
                        })
                    }
                    _ => None,
                };
                match next {
                    Some(next) => *st = next,
                    None => {
                        return Err("snapshot state changed while starting the fork dump".into());
                    }
                }
                Ok(rx)
            }
            Err(e) => {
                // VMM rejected the fork before creating a child (e.g. a VM
                // configuration incompatible with fork(2)). SnapshotPause
                // already paused the guest, so release it before reporting.
                let resume = ch.lock().await.resume_vm().await;
                match resume {
                    Ok(()) => {
                        let mut st = self.fork_snapshot.lock().await;
                        let reset = matches!(&*st, ForkSnapshotState::Issuing { id, .. } if id == snapshot_id);
                        if reset {
                            *st = ForkSnapshotState::Idle;
                        }
                        Err(e)
                    }
                    Err(re) => {
                        let mut st = self.fork_snapshot.lock().await;
                        let reset = matches!(&*st, ForkSnapshotState::Issuing { id, .. } if id == snapshot_id);
                        if reset {
                            *st = ForkSnapshotState::Paused {
                                id: snapshot_id.to_string(),
                                deadline: Instant::now(),
                            };
                        }
                        Err(format!("snapshot fork failed: {e}; resume failed: {re}").into())
                    }
                }
            }
        }
    }

    /// Finish a fork snapshot once the VMM terminal event has arrived.
    pub async fn fork_snapshot_finish(
        &mut self,
        snapshot_id: &str,
        spec_dir: &str,
        wait_result: CResult<u64>,
    ) -> CResult<u64> {
        {
            let mut st = self.fork_snapshot.lock().await;
            let next = match &*st {
                ForkSnapshotState::Dumping { id, paused, .. } if id == snapshot_id => {
                    if *paused {
                        ForkSnapshotState::Paused {
                            id: snapshot_id.to_string(),
                            deadline: Instant::now()
                                + Duration::from_secs(FORK_SNAPSHOT_RENEW_SECS),
                        }
                    } else {
                        ForkSnapshotState::Idle
                    }
                }
                ForkSnapshotState::Expired { id } if id == snapshot_id => {
                    return Err(
                        "snapshot freeze lease expired; the shim released the sandbox itself"
                            .into(),
                    );
                }
                _ => return Err("snapshot is no longer dumping".into()),
            };
            *st = next;
        }
        match wait_result {
            Ok(written_bytes) => {
                self.store_pause_snapshot_metadata(spec_dir).await?;
                Ok(written_bytes)
            }
            Err(e) => Err(e),
        }
    }

    /// Resume the VM paused by [Self::fork_snapshot_pause]. Legal while the
    /// forked dump is still waiting for its terminal VMM event; conflicts
    /// with the `Issuing` phase.
    pub async fn fork_snapshot_resume(&mut self, snapshot_id: &str) -> CResult<()> {
        let mut st = self.fork_snapshot.lock().await;
        enum ResumeMode {
            Paused,
            Dumping,
        }
        let mode = match &*st {
            ForkSnapshotState::Idle => return Ok(()),
            ForkSnapshotState::Paused { id, .. } if id == snapshot_id => ResumeMode::Paused,
            ForkSnapshotState::Dumping { id, paused, .. } if id == snapshot_id => {
                if !*paused {
                    return Ok(());
                }
                ResumeMode::Dumping
            }
            ForkSnapshotState::Issuing { id, .. } if id == snapshot_id => {
                return Err(
                    "snapshot is being initiated; resume conflicts with an in-flight VmSnapshot"
                        .into(),
                );
            }
            ForkSnapshotState::Expired { id } if id == snapshot_id => {
                return Err(
                    "snapshot freeze lease expired; the shim released the sandbox itself".into(),
                );
            }
            _ => return Err("snapshot id does not match frozen VM".into()),
        };
        self.ch
            .as_ref()
            .ok_or("hypervisor is unavailable")?
            .lock()
            .await
            .resume_vm()
            .await?;
        match mode {
            ResumeMode::Paused => *st = ForkSnapshotState::Idle,
            ResumeMode::Dumping => {
                if let ForkSnapshotState::Dumping { paused, .. } = &mut *st {
                    *paused = false;
                }
            }
        }
        Ok(())
    }

    /// Extend the freeze lease of an active fork snapshot transaction.
    pub async fn fork_snapshot_renew(&self, snapshot_id: &str) -> CResult<()> {
        let mut st = self.fork_snapshot.lock().await;
        match &mut *st {
            ForkSnapshotState::Paused { id, deadline }
            | ForkSnapshotState::Issuing { id, deadline }
            | ForkSnapshotState::Dumping { id, deadline, .. }
                if id == snapshot_id =>
            {
                *deadline = Instant::now() + Duration::from_secs(FORK_SNAPSHOT_RENEW_SECS);
                Ok(())
            }
            ForkSnapshotState::Expired { id } if id == snapshot_id => {
                Err("snapshot freeze lease expired; the shim released the sandbox itself".into())
            }
            _ => Err("snapshot is no longer frozen".into()),
        }
    }

    fn arm_fork_snapshot_recovery(&self, snapshot_id: &str, ch: Arc<Mutex<CH::CubeHypervisor>>) {
        let marker = self.fork_snapshot.clone();
        let snapshot_id = snapshot_id.to_string();
        let log = self.log.clone();
        tokio::spawn(async move {
            let mut failures: u32 = 0;
            loop {
                tokio::time::sleep(SNAPSHOT_RECOVERY_INTERVAL).await;
                let need_resume = {
                    let st = marker.lock().await;
                    match &*st {
                        ForkSnapshotState::Issuing { .. } => {
                            failures = 0;
                            continue;
                        }
                        ForkSnapshotState::Paused { id, deadline } if id == &snapshot_id => {
                            if Instant::now() < *deadline {
                                failures = 0;
                                continue;
                            }
                            true
                        }
                        ForkSnapshotState::Dumping {
                            id,
                            deadline,
                            paused,
                        } if id == &snapshot_id => {
                            if !*paused {
                                return;
                            }
                            if Instant::now() < *deadline {
                                failures = 0;
                                continue;
                            }
                            true
                        }
                        _ => return,
                    }
                };
                if !need_resume {
                    continue;
                }
                let result = match ch.try_lock() {
                    Ok(hypervisor) => hypervisor.resume_vm().await,
                    Err(_) => continue,
                };
                match result {
                    Ok(()) => {
                        let mut st = marker.lock().await;
                        let dumping = matches!(
                            &*st,
                            ForkSnapshotState::Dumping { id, .. } if id == &snapshot_id
                        );
                        if dumping {
                            if let ForkSnapshotState::Dumping { paused, .. } = &mut *st {
                                *paused = false;
                            }
                            warnf!(
                                log,
                                "snapshot {} auto-released while its dump was still in flight",
                                snapshot_id
                            );
                        } else {
                            *st = ForkSnapshotState::Expired {
                                id: snapshot_id.clone(),
                            };
                            warnf!(
                                log,
                                "snapshot {} auto-released after Cubelet did not resume it",
                                snapshot_id
                            );
                        }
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
                        *marker.lock().await = ForkSnapshotState::Expired {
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
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::log::Log;
    use containerd_shim::protos::protobuf::MessageDyn;
    use tokio::sync::mpsc::channel;

    fn new_sb() -> SandBox {
        let (tx, _rx) = channel::<(String, Box<dyn MessageDyn>)>(16);
        SandBox::new("ut-fork".to_string(), Log::default(), false, tx)
    }

    #[tokio::test]
    async fn fork_snapshot_state_machine_admits_resume_only_after_issuing() {
        let mut sb = new_sb();
        assert!(!sb.fork_snapshot_active().await);
        assert!(sb
            .fork_snapshot_begin("snap-1", "/tmp/spec", None, SnapshotType::Full)
            .await
            .unwrap_err()
            .to_string()
            .contains("has not been paused"));

        // While VmSnapshot is being issued, resume must not run concurrently.
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Issuing {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
        };
        assert!(sb.fork_snapshot_active().await);
        assert!(sb
            .fork_snapshot_resume("snap-1")
            .await
            .unwrap_err()
            .to_string()
            .contains("being initiated"));
        assert!(sb.fork_snapshot_renew("snap-1").await.is_ok());

        // Once the VMM returned and the child is dumping with the VM already
        // resumed, resume is an idempotent no-op and finish clears the state.
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Dumping {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
            paused: false,
        };
        assert!(sb.fork_snapshot_resume("snap-1").await.is_ok());
        let err = sb
            .fork_snapshot_finish("snap-1", "/tmp/spec", Err("dump failed".into()))
            .await
            .unwrap_err();
        assert!(err.to_string().contains("dump failed"));
        assert!(!sb.fork_snapshot_active().await);
    }

    #[tokio::test]
    async fn fork_snapshot_finish_keeps_the_hold_while_still_paused() {
        let mut sb = new_sb();
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Dumping {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
            paused: true,
        };
        let err = sb
            .fork_snapshot_finish("snap-1", "/tmp/spec", Err("dump failed".into()))
            .await
            .unwrap_err();
        assert!(err.to_string().contains("dump failed"));
        assert!(sb.fork_snapshot_active().await);
        assert!(matches!(
            &*sb.fork_snapshot.lock().await,
            ForkSnapshotState::Paused { id, .. } if id == "snap-1"
        ));
    }

    #[tokio::test]
    async fn fork_snapshot_rejects_legacy_frozen_state() {
        let mut sb = new_sb();
        // Legacy Task.Update capture holds the old state; the new RPC path
        // must not start on top of it.
        *sb.snapshot_frozen.lock().await = super::super::SnapshotFreezeState::Frozen {
            id: "old-snap".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
            hold: super::super::SnapshotHold::VmPaused,
        };
        assert!(!sb.fork_snapshot_active().await);
        assert!(sb
            .fork_snapshot_pause("snap-1")
            .await
            .unwrap_err()
            .to_string()
            .contains("already in progress"));
        assert!(!sb.fork_snapshot_active().await);
    }
}
