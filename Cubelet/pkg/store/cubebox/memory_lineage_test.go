// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"encoding/json"
	"testing"
)

func TestBindLaunchAncestorOnceDoesNotOverwrite(t *testing.T) {
	cb := &CubeBox{}
	cb.BindLaunchAncestorOnce("snap-customer")
	cb.BindLaunchAncestorOnce("tpl-later")
	if got := cb.LaunchAncestorID(); got != "snap-customer" {
		t.Fatalf("ancestor = %q, want snap-customer", got)
	}
}

func TestClearRuntimeLineageKeepsAncestor(t *testing.T) {
	cb := &CubeBox{}
	cb.BindRuntimeBase("snap-runtime")
	cb.BindRestoreBase("snap-restore")
	cb.BindLaunchAncestorOnce("tpl-T")
	cb.ClearRuntimeLineage()
	if cb.RuntimeBaseID() != "" || cb.RestoreBaseID() != "" {
		t.Fatalf("runtime bases = %q %q, want empty", cb.RuntimeBaseID(), cb.RestoreBaseID())
	}
	if got := cb.LaunchAncestorID(); got != "tpl-T" {
		t.Fatalf("ancestor = %q, want tpl-T", got)
	}
	if cb.MemoryLineage == nil {
		t.Fatal("cleared lineage must stay non-nil so it remains authoritative")
	}
}

// An empty lineage and a nil lineage both mean "no base": annotations must
// never be consulted, so a restarted sandbox cannot inherit pre-restart memory.
func TestLineageIgnoresCreateAnnotations(t *testing.T) {
	for _, lineage := range []*MemoryLineage{nil, {}} {
		cb := &CubeBox{MemoryLineage: lineage}
		cb.AddAnnotations(map[string]string{
			"cube.master.runtime.snapshot.id":     "snap-old",
			"cube.master.appsnapshot.template.id": "tpl-T",
		})
		if got := cb.RuntimeBaseID(); got != "" {
			t.Fatalf("runtime = %q, want empty", got)
		}
		if got := cb.RestoreBaseID(); got != "" {
			t.Fatalf("restore = %q, want empty", got)
		}
		if got := cb.LaunchAncestorID(); got != "" {
			t.Fatalf("ancestor = %q, want empty", got)
		}
	}
}

func TestMemoryLineageDeepCopyIsDetached(t *testing.T) {
	cb := &CubeBox{}
	cb.BindRuntimeBase("snap-1")
	copied := cb.DeepCopy()
	copied.BindRuntimeBase("snap-2")
	if got := cb.RuntimeBaseID(); got != "snap-1" {
		t.Fatalf("original runtime base = %q, want snap-1", got)
	}
}

func TestNilAndEmptyLineageResolveEmpty(t *testing.T) {
	var nilBox *CubeBox
	if nilBox.RuntimeBaseID() != "" || nilBox.RestoreBaseID() != "" || nilBox.LaunchAncestorID() != "" {
		t.Fatal("nil cubebox must resolve no bases")
	}
	empty := &CubeBox{MemoryLineage: &MemoryLineage{}}
	if empty.RuntimeBaseID() != "" || empty.RestoreBaseID() != "" || empty.LaunchAncestorID() != "" {
		t.Fatal("empty lineage must resolve no bases")
	}
}

func TestRecoveryMemorySourcesNormalizesAndDeduplicates(t *testing.T) {
	cb := &CubeBox{
		MemoryLineage: &MemoryLineage{
			RollbackGuards: []string{" snap-a ", "", "snap-b", "snap-a", "   "},
			Restore:        &MemoryBase{SnapshotID: " snap-b "},
		},
	}
	got := cb.RecoveryMemorySources()
	want := []string{"snap-a", "snap-b"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("RecoveryMemorySources() = %v, want %v", got, want)
	}
	// Original persisted slice must not be mutated.
	if len(cb.MemoryLineage.RollbackGuards) != 5 || cb.MemoryLineage.RollbackGuards[0] != " snap-a " {
		t.Fatalf("original RollbackGuards mutated: %v", cb.MemoryLineage.RollbackGuards)
	}

	cb.MemoryLineage.Restore = &MemoryBase{SnapshotID: " snap-c "}
	got = cb.RecoveryMemorySources()
	want = []string{"snap-a", "snap-b", "snap-c"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("RecoveryMemorySources() = %v, want %v", got, want)
	}
}

// The fingerprint travels with the lineage: a row that round-trips through
// its JSON blob (Cubelet restart) must keep guarding the same bases.
func TestMemoryFingerprintSurvivesJSONRoundTrip(t *testing.T) {
	cb := &CubeBox{}
	cb.BindRuntimeBaseWithFingerprint("snap-1", "memfp-v1:runtime")
	cb.BindRestoreBaseWithFingerprint("snap-1", "memfp-v1:restore")
	cb.BindLaunchAncestorOnceWithFingerprint("tpl-T", "memfp-v1:ancestor")

	body, err := json.Marshal(cb.MemoryLineage)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	loaded := &MemoryLineage{}
	if err := json.Unmarshal(body, loaded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// The accessors live on CubeBox; wrap the reloaded lineage like the
	// row loader does after a restart.
	reloaded := &CubeBox{MemoryLineage: loaded}
	if got := reloaded.RuntimeBaseFingerprint(); got != "memfp-v1:runtime" {
		t.Fatalf("runtime fp = %q", got)
	}
	if got := reloaded.RestoreBaseFingerprint(); got != "memfp-v1:restore" {
		t.Fatalf("restore fp = %q", got)
	}
	if got := reloaded.LaunchAncestorFingerprint(); got != "memfp-v1:ancestor" {
		t.Fatalf("ancestor fp = %q", got)
	}

	// A legacy row (no fingerprint field) decodes to empty fingerprints, not
	// errors: those bases degrade to trust-on-first-use at the next capture.
	legacy := &MemoryLineage{}
	if err := json.Unmarshal([]byte(`{"runtime":{"snapshot_id":"snap-old"}}`), legacy); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	legacyBox := &CubeBox{MemoryLineage: legacy}
	if legacyBox.RuntimeBaseID() != "snap-old" || legacyBox.RuntimeBaseFingerprint() != "" {
		t.Fatalf("legacy row = %q / %q", legacyBox.RuntimeBaseID(), legacyBox.RuntimeBaseFingerprint())
	}
}

func TestBindWithFingerprintSemantics(t *testing.T) {
	cb := &CubeBox{}
	// Legacy binders must keep working and leave the fingerprint empty.
	cb.BindRuntimeBase("snap-a")
	cb.BindRestoreBase("snap-a")
	if cb.RuntimeBaseFingerprint() != "" || cb.RestoreBaseFingerprint() != "" {
		t.Fatal("legacy bind must not invent a fingerprint")
	}
	// Rebinding with a fingerprint upgrades the same binding.
	cb.BindRuntimeBaseWithFingerprint("snap-a", "memfp-v1:a")
	cb.BindRestoreBaseWithFingerprint("snap-a", "memfp-v1:a")
	if cb.RuntimeBaseFingerprint() != "memfp-v1:a" || cb.RestoreBaseFingerprint() != "memfp-v1:a" {
		t.Fatal("fingerprint bind failed")
	}
	// Rebinding to a different id resets the fingerprint with it.
	cb.BindRuntimeBaseWithFingerprint("snap-b", "")
	if cb.RuntimeBaseID() != "snap-b" || cb.RuntimeBaseFingerprint() != "" {
		t.Fatalf("rebind = %q / %q", cb.RuntimeBaseID(), cb.RuntimeBaseFingerprint())
	}
	// Ancestor stamping is once-only, fingerprint included: a later
	// fingerprinted stamp must not overwrite an earlier one (or empty it).
	cb.BindLaunchAncestorOnceWithFingerprint("tpl-T", "memfp-v1:t")
	cb.BindLaunchAncestorOnceWithFingerprint("tpl-T", "memfp-v1:tampered")
	if got := cb.LaunchAncestorFingerprint(); got != "memfp-v1:t" {
		t.Fatalf("ancestor fp = %q, want the first stamp", got)
	}

	// Refresh fills only an empty slot and never overwrites a record.
	fresh := &CubeBox{}
	fresh.RefreshRuntimeBaseFingerprint("memfp-v1:new")
	if got := fresh.RuntimeBaseFingerprint(); got != "" {
		t.Fatalf("refresh over missing binding must be a no-op, got %q", got)
	}
	fresh.BindRuntimeBase("snap-c")
	fresh.RefreshRuntimeBaseFingerprint("memfp-v1:c")
	fresh.RefreshRuntimeBaseFingerprint("memfp-v1:other")
	if got := fresh.RuntimeBaseFingerprint(); got != "memfp-v1:c" {
		t.Fatalf("refresh = %q, want first value only", got)
	}
}
