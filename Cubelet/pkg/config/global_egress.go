// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package config

import "sync"

// GlobalEgressAppliedStatus records the most recent global egress policy sync
// result on this node, published to CubeOps on registration and heartbeats.
type GlobalEgressAppliedStatus struct {
	Synced          bool
	AppliedRevision int64
	DenyCount       int
	AllowCount      int
	LastError       string
}

var (
	globalEgressStatusMu sync.RWMutex
	globalEgressStatus   GlobalEgressAppliedStatus
)

// SetGlobalEgressAppliedStatus records the latest successful global egress sync status.
func SetGlobalEgressAppliedStatus(status GlobalEgressAppliedStatus) {
	status.Synced = true
	globalEgressStatusMu.Lock()
	globalEgressStatus = status
	globalEgressStatusMu.Unlock()
}

// RecordGlobalEgressError records a reload/validation/sync error without
// clobbering the last successfully applied revision or entry counts.
func RecordGlobalEgressError(err error) {
	if err == nil {
		return
	}
	globalEgressStatusMu.Lock()
	globalEgressStatus.LastError = err.Error()
	globalEgressStatusMu.Unlock()
}

// ResetGlobalEgressAppliedStatus clears the recorded status (for tests).
func ResetGlobalEgressAppliedStatus() {
	globalEgressStatusMu.Lock()
	globalEgressStatus = GlobalEgressAppliedStatus{}
	globalEgressStatusMu.Unlock()
}

// GetGlobalEgressAppliedStatus returns a snapshot of the last sync status.
func GetGlobalEgressAppliedStatus() GlobalEgressAppliedStatus {
	globalEgressStatusMu.RLock()
	defer globalEgressStatusMu.RUnlock()
	return globalEgressStatus
}
