// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"slices"
	"strings"
)

// MemoryBase is one memory-lineage binding. SnapshotID is never empty;
// a nil *MemoryBase means "no base".
//
// Fingerprint (memfp-v1:...) is the integrity fingerprint of the base's
// memory volume, recorded at the trusted moment the VM was restored from it
// (create/rollback attach, or trust-on-first-use at capture for legacy
// rows). Overlay-based capture (incremental, content rebase) and restore
// are only correct while the base volume still matches it.
type MemoryBase struct {
	SnapshotID string `json:"snapshot_id"`
	// Master-allocated rollback generation. Zero for legacy and launch bases.
	SandboxGen uint32 `json:"sandbox_gen,omitempty"`
	// Fingerprint (memfp-v1:...) is the integrity fingerprint of the base's
	// memory volume, recorded at the trusted moment the binding was made.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// MemoryLineage is the sandbox's memory-snapshot ancestry. It is the only
// source of truth: resolvers never fall back to create-request annotations.
//
// A nil *MemoryLineage is treated as "no memory base" — the same as an empty
// struct. Restart rebuilds a CubeBox with an empty lineage, so the next
// commit or pause is a full memory capture without a special-case invalidate
// call.
type MemoryLineage struct {
	Runtime  *MemoryBase `json:"runtime,omitempty"`
	Restore  *MemoryBase `json:"restore,omitempty"`
	Ancestor *MemoryBase `json:"ancestor,omitempty"`
	// An interrupted rollback may leave either image in use. These IDs
	// block cleanup only. They are never capture bases or inventory labels.
	RollbackGuards []string `json:"rollback_guards,omitempty"`
}

func (l *MemoryLineage) DeepCopy() *MemoryLineage {
	if l == nil {
		return nil
	}
	copied := *l
	copied.Runtime = l.Runtime.DeepCopy()
	copied.Restore = l.Restore.DeepCopy()
	copied.Ancestor = l.Ancestor.DeepCopy()
	copied.RollbackGuards = slices.Clone(l.RollbackGuards)
	return &copied
}

func (b *MemoryBase) DeepCopy() *MemoryBase {
	if b == nil {
		return nil
	}
	copied := *b
	return &copied
}

func (cb *CubeBox) MemoryLineageCopy() *MemoryLineage {
	if cb == nil {
		return nil
	}
	cb.memoryLineageLock.RLock()
	defer cb.memoryLineageLock.RUnlock()
	return cb.MemoryLineage.DeepCopy()
}

// RecoveryMemorySources includes both possible mappings of an interrupted rollback.
func (cb *CubeBox) RecoveryMemorySources() []string {
	lineage := cb.MemoryLineageCopy()
	if lineage == nil {
		return nil
	}
	guards := lineage.RollbackGuards
	lineage.RollbackGuards = nil
	for _, id := range guards {
		lineage.guardSnapshot(id)
	}
	if lineage.Restore != nil {
		lineage.guardSnapshot(lineage.Restore.SnapshotID)
	}
	return lineage.RollbackGuards
}

func (cb *CubeBox) RestoreMemoryLineage(lineage *MemoryLineage) {
	if cb == nil {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	cb.MemoryLineage = lineage.DeepCopy()
}

// RuntimeBaseID is the snapshot whose memory the next soft-dirty commit
// clones. Empty means there is no incremental base.
func (cb *CubeBox) RuntimeBaseID() string {
	return memoryBaseID(cb, func(l *MemoryLineage) *MemoryBase { return l.Runtime })
}

// RestoreBaseID is the snapshot the running VM was last restored from.
// Commit does not advance it. Empty means pagemap_anon has no base.
func (cb *CubeBox) RestoreBaseID() string {
	return cb.RestoreBase().SnapshotID
}

// RestoreBase reads the identity and generation under one lock so a List
// racing rollback cannot report the old snapshot with the new generation.
func (cb *CubeBox) RestoreBase() MemoryBase {
	if cb == nil {
		return MemoryBase{}
	}
	cb.memoryLineageLock.RLock()
	defer cb.memoryLineageLock.RUnlock()
	if cb.MemoryLineage == nil || cb.MemoryLineage.Restore == nil {
		return MemoryBase{}
	}
	base := *cb.MemoryLineage.Restore
	base.SnapshotID = strings.TrimSpace(base.SnapshotID)
	return base
}

// LaunchAncestorID is the template or customer snapshot this sandbox was
// first started from. Pause may clone it only when it is still the last
// restore.
func (cb *CubeBox) LaunchAncestorID() string {
	return memoryBaseID(cb, func(l *MemoryLineage) *MemoryBase { return l.Ancestor })
}

func memoryBaseID(cb *CubeBox, pick func(*MemoryLineage) *MemoryBase) string {
	if cb == nil || pick == nil {
		return ""
	}
	cb.memoryLineageLock.RLock()
	defer cb.memoryLineageLock.RUnlock()
	if cb.MemoryLineage == nil {
		return ""
	}
	base := pick(cb.MemoryLineage)
	if base == nil {
		return ""
	}
	return strings.TrimSpace(base.SnapshotID)
}

// memoryBaseFingerprint returns the recorded fingerprint of a binding.
// Empty means unrecorded: legacy rows, or a binding whose base volume was
// never fingerprinted at a trusted moment.
func memoryBaseFingerprint(cb *CubeBox, pick func(*MemoryLineage) *MemoryBase) string {
	if cb == nil || pick == nil {
		return ""
	}
	cb.memoryLineageLock.RLock()
	defer cb.memoryLineageLock.RUnlock()
	if cb.MemoryLineage == nil {
		return ""
	}
	base := pick(cb.MemoryLineage)
	if base == nil {
		return ""
	}
	return strings.TrimSpace(base.Fingerprint)
}

// RestoreBaseFingerprint is the recorded fingerprint of the last-restore
// base's memory volume.
func (cb *CubeBox) RestoreBaseFingerprint() string {
	return memoryBaseFingerprint(cb, func(l *MemoryLineage) *MemoryBase { return l.Restore })
}

// RuntimeBaseFingerprint is the recorded fingerprint of the runtime
// (next-commit) base's memory volume.
func (cb *CubeBox) RuntimeBaseFingerprint() string {
	return memoryBaseFingerprint(cb, func(l *MemoryLineage) *MemoryBase { return l.Runtime })
}

// LaunchAncestorFingerprint is the recorded fingerprint of the launch
// ancestor's memory volume.
func (cb *CubeBox) LaunchAncestorFingerprint() string {
	return memoryBaseFingerprint(cb, func(l *MemoryLineage) *MemoryBase { return l.Ancestor })
}

// BindRuntimeBase records the snapshot the next incremental commit clones.
// An empty id is a no-op; clearing is ClearRuntimeBase.
func (cb *CubeBox) BindRuntimeBase(snapshotID string) {
	cb.bindMemoryBase(snapshotID, "", func(l *MemoryLineage, base *MemoryBase) {
		l.Runtime = base
	})
}

// BindRuntimeBaseWithFingerprint also records the base volume's memfp
// fingerprint alongside the binding.
func (cb *CubeBox) BindRuntimeBaseWithFingerprint(snapshotID, fingerprint string) {
	cb.bindMemoryBase(snapshotID, fingerprint, func(l *MemoryLineage, base *MemoryBase) {
		l.Runtime = base
	})
}

// BindRestoreBase records the snapshot the VM was last restored from.
// An empty id is a no-op.
func (cb *CubeBox) BindRestoreBase(snapshotID string) {
	cb.bindMemoryBase(snapshotID, "", func(l *MemoryLineage, base *MemoryBase) {
		l.Restore = base
	})
}

// BindRestoreBaseWithFingerprint also records the base volume's memfp
// fingerprint alongside the binding.
func (cb *CubeBox) BindRestoreBaseWithFingerprint(snapshotID, fingerprint string) {
	cb.bindMemoryBase(snapshotID, fingerprint, func(l *MemoryLineage, base *MemoryBase) {
		l.Restore = base
		l.RollbackGuards = nil
	})
}

// GuardRollbackTarget records the target before dispatch. Keep earlier
// candidates if another rollback starts before the outcome is known.
func (cb *CubeBox) GuardRollbackTarget(snapshotID string) {
	if cb == nil {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	cb.ensureMemoryLineageLocked().guardSnapshot(snapshotID)
}

func (l *MemoryLineage) guardSnapshot(snapshotID string) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID != "" && !slices.Contains(l.RollbackGuards, snapshotID) {
		l.RollbackGuards = append(l.RollbackGuards, snapshotID)
	}
}

// MayUseMemorySnapshot checks the confirmed restore and rollback candidates
// under the same lock so cleanup cannot miss a target during activation.
func (cb *CubeBox) MayUseMemorySnapshot(snapshotID string) bool {
	if cb == nil || snapshotID == "" {
		return false
	}
	cb.memoryLineageLock.RLock()
	defer cb.memoryLineageLock.RUnlock()
	l := cb.MemoryLineage
	return l != nil && ((l.Restore != nil && strings.TrimSpace(l.Restore.SnapshotID) == snapshotID) ||
		slices.Contains(l.RollbackGuards, snapshotID))
}

// BindRollbackBase advances both bases when the VM actually changes.
// Later commits advance only Runtime, never Restore or its generation.
func (cb *CubeBox) BindRollbackBase(snapshotID string, sandboxGen uint32) {
	cb.bindMemoryBase(snapshotID, "", func(l *MemoryLineage, base *MemoryBase) {
		l.Runtime = base
		l.Restore = &MemoryBase{SnapshotID: base.SnapshotID, SandboxGen: sandboxGen}
		l.RollbackGuards = nil
	})
}

// BindRollbackBaseWithFingerprint also stamps the base volume's memfp
// fingerprint recorded at the trusted rollback moment, so any capture tier
// cloning this base later can re-verify it.
func (cb *CubeBox) BindRollbackBaseWithFingerprint(snapshotID string, sandboxGen uint32, fingerprint string) {
	cb.bindMemoryBase(snapshotID, fingerprint, func(l *MemoryLineage, base *MemoryBase) {
		l.Runtime = base
		l.Restore = &MemoryBase{SnapshotID: base.SnapshotID, SandboxGen: sandboxGen, Fingerprint: base.Fingerprint}
		l.RollbackGuards = nil
	})
}

// BindLaunchAncestorOnce records the start image the first time it is known.
// Later calls do not overwrite it, so Resume cannot replace a customer
// snapshot with the pause package.
func (cb *CubeBox) BindLaunchAncestorOnce(snapshotID string) {
	cb.BindLaunchAncestorOnceWithFingerprint(snapshotID, "")
}

// BindLaunchAncestorOnceWithFingerprint is BindLaunchAncestorOnce with the
// ancestor volume's memfp fingerprint; like the id, the fingerprint is only
// stamped while the binding is still empty.
func (cb *CubeBox) BindLaunchAncestorOnceWithFingerprint(snapshotID, fingerprint string) {
	snapshotID = strings.TrimSpace(snapshotID)
	if cb == nil || snapshotID == "" {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	l := cb.ensureMemoryLineageLocked()
	if l.Ancestor != nil && strings.TrimSpace(l.Ancestor.SnapshotID) != "" {
		return
	}
	l.Ancestor = &MemoryBase{SnapshotID: snapshotID, Fingerprint: strings.TrimSpace(fingerprint)}
}

// RefreshRestoreBaseFingerprint fills the fingerprint of an existing restore
// binding without re-binding the id. Used by the capture tiers'
// trust-on-first-use path so a legacy row without a fingerprint is guarded
// from the first verified capture onward. No-op when the binding is missing
// or already carries a fingerprint.
func (cb *CubeBox) RefreshRestoreBaseFingerprint(fingerprint string) {
	cb.refreshMemoryBaseFingerprint(fingerprint, func(l *MemoryLineage) *MemoryBase { return l.Restore })
}

// RefreshRuntimeBaseFingerprint is RefreshRestoreBaseFingerprint for the
// runtime binding.
func (cb *CubeBox) RefreshRuntimeBaseFingerprint(fingerprint string) {
	cb.refreshMemoryBaseFingerprint(fingerprint, func(l *MemoryLineage) *MemoryBase { return l.Runtime })
}

// RefreshLaunchAncestorFingerprint is RefreshRestoreBaseFingerprint for the
// launch-ancestor binding.
func (cb *CubeBox) RefreshLaunchAncestorFingerprint(fingerprint string) {
	cb.refreshMemoryBaseFingerprint(fingerprint, func(l *MemoryLineage) *MemoryBase { return l.Ancestor })
}

func (cb *CubeBox) refreshMemoryBaseFingerprint(fingerprint string, pick func(*MemoryLineage) *MemoryBase) {
	fingerprint = strings.TrimSpace(fingerprint)
	if cb == nil || fingerprint == "" {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	if cb.MemoryLineage == nil {
		return
	}
	base := pick(cb.MemoryLineage)
	if base == nil || base.Fingerprint != "" {
		return
	}
	base.Fingerprint = fingerprint
}

// ClearRuntimeBase disables soft-dirty commits without losing the last
// restore. A capture may still use pagemap_anon against that image.
func (cb *CubeBox) ClearRuntimeBase() {
	if cb == nil {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	l := cb.ensureMemoryLineageLocked()
	l.Runtime = nil
}

// legacyInvalidMemoryBaseID is a marker that older Cubelets wrote into the
// restore-base label to mean "no usable base". Rows on disk still carry the
// literal even though nothing writes it anymore. Backfilling it would only
// cause one pointless catalog lookup and a warn on the next capture, so it is
// skipped here.
const legacyInvalidMemoryBaseID = "invalid-runtime-restore-base"

// ReconcileRecoveredMemoryLineage turns a freshly loaded row's durable metadata
// into the lineage this process will trust.
//
// legacyRestoreLabel is the pre-MemoryLineage restore binding, or "" when the
// caller has none. The caller passes the value instead of this method reading
// Labels so the "which metadata keys count as evidence" decision stays in the
// recovery loop that also decides which keys Create strips.
//
// Must be called before the row is published to the store: it takes no MetaLock
// because there is no concurrent writer yet.
func (cb *CubeBox) ReconcileRecoveredMemoryLineage(legacyRestoreLabel string) {
	if cb == nil {
		return
	}
	// Prepared cannot tell whether the shim switched images. Protect both
	// candidates from cleanup without trusting either for capture or List.
	if cb.recoveredRollbackOutcomeUnknown() {
		cb.memoryLineageLock.Lock()
		defer cb.memoryLineageLock.Unlock()
		l := cb.ensureMemoryLineageLocked()
		if l.Restore != nil {
			l.guardSnapshot(l.Restore.SnapshotID)
		}
		l.Runtime = nil
		l.Restore = nil
		return
	}
	// A row that already carries a lineage was written by a build that knows
	// this field; its bindings are authoritative.
	if cb.MemoryLineage != nil {
		return
	}
	// Legacy row: make "no base" explicit so nil never leaks past recovery.
	cb.RestoreMemoryLineage(&MemoryLineage{})
	if cb.LastRestartAt != 0 {
		return // guest memory was replaced after the label was stamped
	}
	// Only Restore is backfilled. Runtime drives the soft-dirty path, whose
	// bitmap state is unknowable after a Cubelet restart; leaving it empty
	// routes the next capture to Tier 2 (pagemap_anon since last restore),
	// which is exactly what Restore describes.
	if id := strings.TrimSpace(legacyRestoreLabel); id != "" && id != legacyInvalidMemoryBaseID {
		cb.BindRestoreBase(id)
	}
}

func (cb *CubeBox) recoveredRollbackOutcomeUnknown() bool {
	epoch := cb.GuestMetricsEpochCopy()
	return epoch != nil &&
		epoch.State == GuestMetricsEpochPrepared &&
		epoch.Reason == GuestMetricsEpochRollback
}

// ClearRuntimeLineage drops the commit base and the last-restore base.
// The launch ancestor is kept so Pause can still name the start image, but
// with no restore base it must not incremental-overlay onto that image.
// Used when the VM memory was replaced from a source Cubelet cannot reflink
// (opaque resume). Restart does not call this: the rebuilt CubeBox simply
// has an empty lineage.
func (cb *CubeBox) ClearRuntimeLineage() {
	if cb == nil {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	l := cb.ensureMemoryLineageLocked()
	l.Runtime = nil
	l.Restore = nil
	l.RollbackGuards = nil
}

func (cb *CubeBox) bindMemoryBase(snapshotID string, fingerprint string, assign func(*MemoryLineage, *MemoryBase)) {
	snapshotID = strings.TrimSpace(snapshotID)
	if cb == nil || assign == nil || snapshotID == "" {
		return
	}
	cb.memoryLineageLock.Lock()
	defer cb.memoryLineageLock.Unlock()
	l := cb.ensureMemoryLineageLocked()
	assign(l, &MemoryBase{SnapshotID: snapshotID, Fingerprint: strings.TrimSpace(fingerprint)})
}

func (cb *CubeBox) ensureMemoryLineageLocked() *MemoryLineage {
	if cb.MemoryLineage == nil {
		cb.MemoryLineage = &MemoryLineage{}
	}
	return cb.MemoryLineage
}
