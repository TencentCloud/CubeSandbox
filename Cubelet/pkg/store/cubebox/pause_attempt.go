// Copyright (c) 2027 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

// PauseAttempt is stored with the sandbox while a Pause is running. A Cubelet
// that restarts in the middle of one finds the record and knows that a pause
// was in flight and how far it got.
type PauseAttempt struct {
	// SnapshotID is the pause snapshot this attempt writes.
	SnapshotID string `json:"snapshot_id"`
	// PrevSnapshotID is the pause.snapshot.id stamp the attempt replaced.
	// Empty when the sandbox had none.
	PrevSnapshotID string `json:"prev_snapshot_id,omitempty"`
	Backend        string `json:"backend,omitempty"`
	// Committed is set in the write that marks the sandbox PAUSED. From then
	// on the pause is finished, not undone.
	Committed bool `json:"committed,omitempty"`
}

func (a *PauseAttempt) DeepCopy() *PauseAttempt {
	if a == nil {
		return nil
	}
	copied := *a
	return &copied
}

// BeginPauseAttempt records that a Pause has started.
func (cb *CubeBox) BeginPauseAttempt(snapshotID, prevSnapshotID, backend string) {
	if cb == nil {
		return
	}
	cb.pauseAttemptLock.Lock()
	defer cb.pauseAttemptLock.Unlock()
	cb.PauseAttempt = &PauseAttempt{
		SnapshotID:     snapshotID,
		PrevSnapshotID: prevSnapshotID,
		Backend:        backend,
	}
}

// CommitPauseAttempt marks the Pause in flight as committed.
func (cb *CubeBox) CommitPauseAttempt() {
	if cb == nil {
		return
	}
	cb.pauseAttemptLock.Lock()
	defer cb.pauseAttemptLock.Unlock()
	if cb.PauseAttempt != nil {
		cb.PauseAttempt.Committed = true
	}
}

// ClearPauseAttempt drops the record: the Pause has ended, either way.
func (cb *CubeBox) ClearPauseAttempt() {
	if cb == nil {
		return
	}
	cb.pauseAttemptLock.Lock()
	defer cb.pauseAttemptLock.Unlock()
	cb.PauseAttempt = nil
}

// ReconcileRecoveredPauseAttempt keeps a sandbox whose Pause was cut off by a
// Cubelet restart at PAUSING. The shim may report the guest as paused, but
// that pause is not done: a sandbox is PAUSED once its attempt is committed.
func (cb *CubeBox) ReconcileRecoveredPauseAttempt() {
	if attempt := cb.PauseAttemptCopy(); attempt == nil || attempt.Committed {
		return
	}
	for _, c := range cb.AllContainers() {
		if c == nil || c.Status == nil {
			continue
		}
		_ = c.Status.Update(func(status Status) (Status, error) {
			if status.PausedAt != 0 {
				status.PausingAt = status.PausedAt
				status.PausedAt = 0
			}
			return status, nil
		})
	}
}

// PauseAttemptCopy returns the record of the Pause in flight, or nil.
func (cb *CubeBox) PauseAttemptCopy() *PauseAttempt {
	if cb == nil {
		return nil
	}
	cb.pauseAttemptLock.RLock()
	defer cb.pauseAttemptLock.RUnlock()
	return cb.PauseAttempt.DeepCopy()
}
