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
/// SnapshotPause:  Idle/Expired -> Paused{awaiting_snapshot=true}
/// Snapshot:       Paused{awaiting_snapshot=true} -> Issuing -> Dumping
///                 Issuing: VMM VmSnapshot is in flight (pause -> serialize ->
///                 fork); Resume waits for this phase to finish.
///                 Dumping: VmSnapshot returned Ok and the forked child is
///                 still writing the memory image. Resume is allowed: it
///                 marks paused=false and resumes the VM while the child keeps
///                 dumping.
/// dump event:     Dumping{paused=true}  -> Paused{awaiting_snapshot=false}
///                 Dumping{paused=false} -> Idle
/// SnapshotResume: waits while Paused{awaiting_snapshot=true} or Issuing;
///                 Paused{awaiting_snapshot=false} -> Idle;
///                 Dumping{paused=true} -> Dumping{paused=false}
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
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum ForkSnapshotResumeAction {
    /// The transaction is in a state where resuming the VM is legal now.
    Ready,
    /// The transaction has not started (or its VmSnapshot call is still in
    /// flight); wait for the next state transition.
    Wait,
    /// Nothing left to resume (already resumed/finished).
    Done,
}

pub(crate) enum ForkSnapshotState {
    Idle,
    Paused {
        id: String,
        deadline: Instant,
        /// True after SnapshotPause while the Snapshot RPC has not started
        /// yet. An early SnapshotResume waits for this flag to clear (either
        /// because the snapshot started or because the attempt failed)
        /// instead of resuming the VM out from under the Snapshot RPC.
        awaiting_snapshot: bool,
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

pub(super) fn bump_tick(tick: &tokio::sync::watch::Sender<u64>) {
    tick.send_modify(|v| *v = v.wrapping_add(1));
}

/// Release a paused transaction whose Snapshot RPC never started. Takes only
/// the fork state and tick locks so it never blocks on Snapshot Phase 1.
pub(crate) async fn release_unstarted_fork_snapshot(
    state: &Mutex<ForkSnapshotState>,
    tick: &tokio::sync::watch::Sender<u64>,
    snapshot_id: &str,
) -> bool {
    let mut st = state.lock().await;
    if let ForkSnapshotState::Paused {
        id,
        awaiting_snapshot,
        ..
    } = &mut *st
    {
        if id == snapshot_id && *awaiting_snapshot {
            *awaiting_snapshot = false;
            bump_tick(tick);
            return true;
        }
    }
    false
}

/// Inspect the transaction without blocking: SnapshotResume uses this to
/// wait when it arrives before the Snapshot RPC has started (or while
/// VmSnapshot itself is still in flight). Takes only the fork state lock so
/// it can observe ->Issuing while Snapshot Phase 1 still holds the sandbox lock.
pub(crate) async fn fork_snapshot_resume_action_state(
    state: &Mutex<ForkSnapshotState>,
    snapshot_id: &str,
) -> CResult<ForkSnapshotResumeAction> {
    let st = state.lock().await;
    match &*st {
        ForkSnapshotState::Idle => Ok(ForkSnapshotResumeAction::Done),
        ForkSnapshotState::Paused {
            id,
            awaiting_snapshot,
            ..
        } if id == snapshot_id => {
            if *awaiting_snapshot {
                Ok(ForkSnapshotResumeAction::Wait)
            } else {
                Ok(ForkSnapshotResumeAction::Ready)
            }
        }
        ForkSnapshotState::Issuing { id, .. } if id == snapshot_id => {
            Ok(ForkSnapshotResumeAction::Wait)
        }
        ForkSnapshotState::Dumping { id, paused, .. } if id == snapshot_id => {
            if *paused {
                Ok(ForkSnapshotResumeAction::Ready)
            } else {
                Ok(ForkSnapshotResumeAction::Done)
            }
        }
        ForkSnapshotState::Expired { id } if id == snapshot_id => {
            Err("snapshot freeze lease expired; the shim released the sandbox itself".into())
        }
        _ => Err("snapshot id does not match frozen VM".into()),
    }
}

/// Extend the freeze lease of an active fork snapshot transaction. Takes only
/// the fork state lock so SnapshotRenew is not blocked by a Phase 1 release.
pub(crate) async fn renew_fork_snapshot(
    state: &Mutex<ForkSnapshotState>,
    snapshot_id: &str,
) -> CResult<()> {
    let mut st = state.lock().await;
    match &mut *st {
        ForkSnapshotState::Paused { id, deadline, .. }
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

impl SandBox {
    /// Cloneable handle to the fork snapshot state so SnapshotRenew can update
    /// the lease deadline without taking the sandbox or lifecycle lock.
    pub(crate) fn fork_snapshot_handle(&self) -> Arc<Mutex<ForkSnapshotState>> {
        self.fork_snapshot.clone()
    }

    /// Cloneable tick sender for the fork snapshot state transitions.
    pub(crate) fn fork_snapshot_tick_handle(&self) -> tokio::sync::watch::Sender<u64> {
        self.fork_snapshot_tick.clone()
    }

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
        let tick = self.fork_snapshot_tick.clone();
        {
            let mut st = self.fork_snapshot.lock().await;
            if !matches!(
                &*st,
                ForkSnapshotState::Idle
                    | ForkSnapshotState::Expired { .. }
                    | ForkSnapshotState::Dumping { paused: false, .. }
            ) {
                return Err("snapshot is already in progress".into());
            }
            *st = ForkSnapshotState::Paused {
                id: snapshot_id.to_string(),
                deadline: Instant::now() + Duration::from_secs(FORK_SNAPSHOT_LEASE_SECS),
                awaiting_snapshot: true,
            };
            bump_tick(&tick);
        }
        self.arm_fork_snapshot_recovery(snapshot_id, ch.clone());
        if let Err(e) = ch.lock().await.pause_vm().await {
            let mut st = self.fork_snapshot.lock().await;
            let reset = matches!(&*st, ForkSnapshotState::Paused { id, .. } if id == snapshot_id);
            if reset {
                *st = ForkSnapshotState::Idle;
                bump_tick(&tick);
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
    ) -> CResult<Option<std::sync::mpsc::Receiver<CH::NotifyEvent>>> {
        if snapshot_id.is_empty() || !std::path::Path::new(spec_dir).is_absolute() {
            return Err("snapshot id and absolute destination are required".into());
        }
        if self.snapshot_is_frozen().await {
            return Err("snapshot is already in progress".into());
        }
        let ch = self.ch.as_ref().ok_or("hypervisor is unavailable")?.clone();
        let tick = self.fork_snapshot_tick.clone();
        {
            let mut st = self.fork_snapshot.lock().await;
            let next = match &*st {
                ForkSnapshotState::Paused {
                    id,
                    deadline,
                    awaiting_snapshot,
                } if id == snapshot_id && *awaiting_snapshot => ForkSnapshotState::Issuing {
                    id: id.clone(),
                    deadline: *deadline,
                },
                ForkSnapshotState::Paused { id, .. } if id == snapshot_id => {
                    return Err("snapshot pause is no longer awaiting this snapshot".into());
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
            bump_tick(&tick);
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
                        awaiting_snapshot: false,
                    })
                }
                _ => None,
            };
            if let Some(next) = restore {
                *st = next;
                bump_tick(&tick);
            }
            return Err(format!("create snapshot dir failed: {e}").into());
        }

        let result = ch
            .lock()
            .await
            .snapshot_vm_fork(
                &destination_url,
                memory_vol_url.clone(),
                snapshot_type,
                true,
            )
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
                    Some(next) => {
                        *st = next;
                        bump_tick(&tick);
                    }
                    None => {
                        return Err("snapshot state changed while starting the fork dump".into());
                    }
                }
                Ok(Some(rx))
            }
            Err(e) => {
                // Some VM configurations (shared/hugepage memory, virtio-mem,
                // dirty_log, ...) are refused by VmFork but supported by the
                // inline path. The guest is already paused, so try the inline
                // snapshot before releasing it.
                warnf!(
                    self.log,
                    "fork snapshot refused ({}), falling back to inline snapshot",
                    e
                );
                let inline = ch
                    .lock()
                    .await
                    .snapshot_vm_with_memory(&destination_url, memory_vol_url, snapshot_type, true)
                    .await;
                let capture_result: CResult<()> = match inline {
                    Ok(()) => self.store_pause_snapshot_metadata(spec_dir).await,
                    Err(err) => Err(err),
                };
                let inline_err = match capture_result {
                    Ok(()) => {
                        let mut st = self.fork_snapshot.lock().await;
                        let next = match &*st {
                            ForkSnapshotState::Issuing { id, deadline } if id == snapshot_id => {
                                Some(ForkSnapshotState::Paused {
                                    id: id.clone(),
                                    deadline: *deadline,
                                    awaiting_snapshot: false,
                                })
                            }
                            _ => None,
                        };
                        match next {
                            Some(next) => {
                                *st = next;
                                bump_tick(&tick);
                                return Ok(None);
                            }
                            None => {
                                return Err(
                                    "snapshot state changed while completing the inline fallback"
                                        .into(),
                                );
                            }
                        }
                    }
                    Err(err) => err,
                };
                // Inline fallback failed too: release the paused guest before
                // reporting the combined error.
                let resume = ch.lock().await.resume_vm().await;
                match resume {
                    Ok(()) => {
                        let mut st = self.fork_snapshot.lock().await;
                        let reset = matches!(&*st, ForkSnapshotState::Issuing { id, .. } if id == snapshot_id);
                        if reset {
                            *st = ForkSnapshotState::Idle;
                            bump_tick(&tick);
                        }
                        Err(format!(
                            "snapshot fork failed: {e}; inline fallback failed: {inline_err}"
                        )
                        .into())
                    }
                    Err(re) => {
                        let mut st = self.fork_snapshot.lock().await;
                        let reset = matches!(&*st, ForkSnapshotState::Issuing { id, .. } if id == snapshot_id);
                        if reset {
                            *st = ForkSnapshotState::Paused {
                                id: snapshot_id.to_string(),
                                deadline: Instant::now(),
                                awaiting_snapshot: false,
                            };
                            bump_tick(&tick);
                        }
                        Err(format!(
                            "snapshot fork failed: {e}; inline fallback failed: {inline_err}; resume failed: {re}"
                        )
                        .into())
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
        let tick = self.fork_snapshot_tick.clone();
        {
            let mut st = self.fork_snapshot.lock().await;
            let next = match &*st {
                ForkSnapshotState::Dumping { id, paused, .. } if id == snapshot_id => {
                    if *paused {
                        ForkSnapshotState::Paused {
                            id: snapshot_id.to_string(),
                            deadline: Instant::now()
                                + Duration::from_secs(FORK_SNAPSHOT_RENEW_SECS),
                            awaiting_snapshot: false,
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
            bump_tick(&tick);
        }
        match wait_result {
            Ok(written_bytes) => {
                self.store_pause_snapshot_metadata(spec_dir).await?;
                Ok(written_bytes)
            }
            Err(e) => Err(e),
        }
    }

    /// Mark a fork-snapshot attempt that failed before/while issuing as no
    /// longer pending, so an early SnapshotResume can resume the paused VM
    /// instead of waiting for a Snapshot RPC that already failed.
    pub(crate) async fn fork_snapshot_begin_failed(&mut self, snapshot_id: &str) {
        let tick = self.fork_snapshot_tick.clone();
        let mut st = self.fork_snapshot.lock().await;
        let next = match &*st {
            ForkSnapshotState::Paused {
                id,
                awaiting_snapshot,
                ..
            } if id == snapshot_id && *awaiting_snapshot => Some(ForkSnapshotState::Paused {
                id: snapshot_id.to_string(),
                deadline: Instant::now() + Duration::from_secs(FORK_SNAPSHOT_RENEW_SECS),
                awaiting_snapshot: false,
            }),
            ForkSnapshotState::Issuing { id, .. } if id == snapshot_id => {
                Some(ForkSnapshotState::Paused {
                    id: snapshot_id.to_string(),
                    deadline: Instant::now() + Duration::from_secs(FORK_SNAPSHOT_RENEW_SECS),
                    awaiting_snapshot: false,
                })
            }
            _ => None,
        };
        if let Some(next) = next {
            *st = next;
            bump_tick(&tick);
        }
    }

    /// Resume the VM paused by [Self::fork_snapshot_pause]. Legal while the
    /// forked dump is still waiting for its terminal VMM event; conflicts
    /// with the `Issuing` phase.
    pub async fn fork_snapshot_resume(&mut self, snapshot_id: &str) -> CResult<()> {
        let tick = self.fork_snapshot_tick.clone();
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
        bump_tick(&tick);
        Ok(())
    }

    /// Extend the freeze lease of an active fork snapshot transaction.
    pub async fn fork_snapshot_renew(&self, snapshot_id: &str) -> CResult<()> {
        renew_fork_snapshot(&self.fork_snapshot, snapshot_id).await
    }

    fn arm_fork_snapshot_recovery(&self, snapshot_id: &str, ch: Arc<Mutex<CH::CubeHypervisor>>) {
        let marker = self.fork_snapshot.clone();
        let tick = self.fork_snapshot_tick.clone();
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
                        ForkSnapshotState::Paused { id, deadline, .. } if id == &snapshot_id => {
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
                            ..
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
                        match &mut *st {
                            ForkSnapshotState::Dumping { id, paused, .. } if id == &snapshot_id => {
                                if *paused {
                                    *paused = false;
                                    bump_tick(&tick);
                                    warnf!(
                                        log,
                                        "snapshot {} auto-released while its dump was still in flight",
                                        snapshot_id
                                    );
                                }
                            }
                            ForkSnapshotState::Paused { id, .. } if id == &snapshot_id => {
                                *st = ForkSnapshotState::Idle;
                                bump_tick(&tick);
                                warnf!(
                                    log,
                                    "snapshot {} auto-released after Cubelet did not resume it",
                                    snapshot_id
                                );
                            }
                            // A newer transaction or an explicit resume already
                            // moved the state on; never overwrite it.
                            _ => {}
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
                        let mut st = marker.lock().await;
                        let still_current = matches!(
                            &*st,
                            ForkSnapshotState::Paused { id, .. }
                                | ForkSnapshotState::Dumping { id, .. }
                                if id == &snapshot_id
                        );
                        if !still_current {
                            return;
                        }
                        *st = ForkSnapshotState::Expired {
                            id: snapshot_id.clone(),
                        };
                        bump_tick(&tick);
                        errf!(
                            log,
                            "snapshot {} could not be released after {} attempts; destroying the VM: {}",
                            snapshot_id,
                            SNAPSHOT_RECOVERY_ATTEMPTS,
                            error
                        );
                        // Keep the state lock so a new transaction cannot start
                        // on the VM while it is being destroyed.
                        let _ = ch.lock().await.delete_vm().await;
                        drop(st);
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

    #[tokio::test]
    async fn abandoned_pause_is_released_and_renew_uses_state_handle() {
        let sb = new_sb();
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Paused {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(5),
            awaiting_snapshot: true,
        };
        let handle = sb.fork_snapshot_handle();
        renew_fork_snapshot(&handle, "snap-1").await.unwrap();
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Wait
        );
        assert!(
            release_unstarted_fork_snapshot(&sb.fork_snapshot, &sb.fork_snapshot_tick, "snap-1")
                .await
        );
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Ready
        );
        assert!(
            !release_unstarted_fork_snapshot(&sb.fork_snapshot, &sb.fork_snapshot_tick, "snap-1")
                .await
        );
    }

    #[tokio::test]
    async fn early_resume_waits_for_snapshot_and_expired_is_retryable() {
        let mut sb = new_sb();
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Paused {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
            awaiting_snapshot: true,
        };
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Wait
        );
        sb.fork_snapshot_begin_failed("snap-1").await;
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Ready
        );
        assert!(matches!(
            &*sb.fork_snapshot.lock().await,
            ForkSnapshotState::Paused {
                awaiting_snapshot: false,
                ..
            }
        ));

        *sb.fork_snapshot.lock().await = ForkSnapshotState::Issuing {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
        };
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Wait
        );
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Dumping {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
            paused: true,
        };
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Ready
        );
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Dumping {
            id: "snap-1".to_string(),
            deadline: Instant::now() + Duration::from_secs(30),
            paused: false,
        };
        assert_eq!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .unwrap(),
            ForkSnapshotResumeAction::Done
        );
        *sb.fork_snapshot.lock().await = ForkSnapshotState::Expired {
            id: "snap-1".to_string(),
        };
        assert!(
            fork_snapshot_resume_action_state(&sb.fork_snapshot, "snap-1")
                .await
                .is_err()
        );
    }
}
