// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestSnapshotInventoryRepairsLostRollbackRegistration(t *testing.T) {
	ctx := context.Background()
	db := snapshotReservationTestDB(t)
	for _, id := range []string{"snap-a", "snap-b"} {
		require.NoError(t, db.Create(&models.SnapshotRecord{SnapshotID: id, Status: StatusReady}).Error)
	}
	register := func(id string, gen uint32) error {
		return AcquireSnapshotRuntimeRef(ctx, SnapshotRuntimeRefInfo{
			SandboxID: "sb", NodeID: "node", SnapshotID: id, SandboxGen: gen,
			MemoryVol: "mem-" + id, RootfsVol: "root-" + id,
		})
	}
	scan := func(id, gen string) {
		t.Helper()
		ref, ok := SnapshotRuntimeRefFromSandboxBriefData(&sandboxtypes.SandboxBriefData{
			SandboxID: "sb", HostID: "node",
			Labels: map[string]string{
				constants.CubeAnnotationRuntimeRestoreSnapshotID:  id,
				constants.CubeAnnotationRuntimeRestoreSnapshotGen: gen,
			},
		})
		require.True(t, ok)
		require.NoError(t, RefreshSnapshotRuntimeRefsFromNode(ctx, "node", "", []SnapshotRuntimeRefInfo{ref}))
	}
	check := func(id string, gen uint32, memory string) {
		t.Helper()
		ref, err := GetActiveSnapshotRuntimeRefBySandbox(ctx, "sb")
		require.NoError(t, err)
		require.Equal(t, id, ref.SnapshotID)
		require.Equal(t, gen, ref.SandboxGen)
		require.Equal(t, memory, ref.MemoryVol)
	}
	require.NoError(t, register("snap-a", 2))
	scan("snap-b", "2") // Conflicting ID at the same generation.
	check("snap-a", 2, "mem-snap-a")

	// The VM restored B, but the master's registration failed. No second RPC.
	require.NoError(t, tombstoneSnapshotRecord(ctx, "snap-a"))
	scan("snap-b", "3")
	check("snap-b", 3, "")
	n, err := CountActiveSnapshotRuntimeRefs(ctx, "snap-a")
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = CountActiveSnapshotRuntimeRefs(ctx, "snap-b")
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	// A late success can supply the physical volumes, but not rewind B.
	require.NoError(t, register("snap-b", 3))
	scan("snap-a", "2")
	scan("snap-b", "3")
	require.Error(t, register("snap-a", 2))
	check("snap-b", 3, "mem-snap-b")

	scan("snap-b", "5") // Same ID, different rootfs generation.
	scan("snap-a", "4")
	check("snap-b", 5, "")
	require.NoError(t, ReleaseSnapshotRuntimeRefsBySandbox(ctx, "sb", "sandbox destroyed"))
	n, err = CountActiveSnapshotRuntimeRefs(ctx, "snap-b")
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSnapshotInventoryRejectsInvalidRestoreGeneration(t *testing.T) {
	for _, gen := range []string{"", "0", "-1", "4294967296", "oops"} {
		_, ok := SnapshotRuntimeRefFromSandboxBriefData(&sandboxtypes.SandboxBriefData{
			SandboxID: "sb", Labels: map[string]string{
				constants.CubeAnnotationRuntimeRestoreSnapshotID:  "snap-a",
				constants.CubeAnnotationRuntimeRestoreSnapshotGen: gen,
			},
		})
		require.False(t, ok, "generation %q", gen)
	}
}

func TestSnapshotInventoryPreservesRollbackAcrossCommit(t *testing.T) {
	active := models.SnapshotRuntimeActive{
		SandboxID: "sb", BindingType: SnapshotRuntimeBindingMemoryBacking,
		SnapshotID: "snap-a", SandboxGen: 2, MemoryVol: "mem-a",
	}
	sb := &sandboxtypes.SandboxBriefData{
		SandboxID:   "sb",
		Labels:      map[string]string{constants.CubeAnnotationRuntimeRestoreSnapshotID: "snap-a"},
		Annotations: map[string]string{constants.CubeAnnotationRuntimeSnapshotID: "snap-b"},
	}
	ref, ok := SnapshotRuntimeRefFromSandboxBriefData(sb)
	if !ok || ref.SnapshotID != "snap-a" || !ref.fromRestoreBase {
		t.Fatalf("commit changed the observed backing: %+v", ref)
	}
	now := time.Now()
	values := snapshotRuntimeActiveRefreshValues(ref, &now, now)
	for _, key := range []string{"memory_vol", "rootfs_vol", "sandbox_gen"} {
		if _, overwrites := values[key]; overwrites {
			t.Fatalf("inventory overwrites rollback field %s", key)
		}
	}
	// A slow List from before a second rollback must not rewind it.
	active.SnapshotID = "snap-c"
	active.SandboxGen++
	if canReplaceObservedBinding(active, ref) {
		t.Fatal("stale restore observation replaced a newer rollback")
	}
	active.SandboxGen, active.MemoryVol = 0, ""
	if !canReplaceObservedBinding(active, ref) {
		t.Fatal("restore label must repair a legacy inventory-only binding")
	}
	sb.Labels = nil
	legacy, ok := SnapshotRuntimeRefFromSandboxBriefData(sb)
	if !ok || canReplaceObservedBinding(active, legacy) {
		t.Fatal("legacy commit base must not replace the backing")
	}
	sb.Annotations[constants.CubeAnnotationRuntimeSnapshotID] = "invalid-runtime-restore-base"
	if _, ok := SnapshotRuntimeRefFromSandboxBriefData(sb); ok {
		t.Fatal("legacy invalidation marker is not a memory backing")
	}
}

func TestSnapshotRuntimeRefFromAnnotationMapParsesLogicalFields(t *testing.T) {
	ref := snapshotRuntimeRefFromAnnotationMap("sb-1", "node-a", "10.0.0.1", map[string]string{
		constants.CubeAnnotationRuntimeSnapshotID:         "snap-1",
		constants.CubeAnnotationRuntimeSnapshotAttachedAt: "2026-05-10T09:00:00Z",
	})

	if ref.SnapshotID != "snap-1" {
		t.Fatalf("SnapshotID=%q, want snap-1", ref.SnapshotID)
	}
	// v5: master no longer carries physical memory_vol on the annotation
	// map; the ref's MemoryVol comes solely from rollback RPC responses.
	if ref.MemoryVol != "" {
		t.Fatalf("MemoryVol=%q, want empty (catalog-owned)", ref.MemoryVol)
	}
	if ref.MemoryDev != "" {
		t.Fatalf("MemoryDev=%q, want empty", ref.MemoryDev)
	}
	if ref.AttachedAt.IsZero() {
		t.Fatal("AttachedAt should be parsed")
	}
}

func TestSnapshotRuntimeActiveModelToInfoUsesActiveStatus(t *testing.T) {
	seen := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	info := snapshotRuntimeActiveModelToInfo(models.SnapshotRuntimeActive{
		SnapshotID:  " snap-1 ",
		SandboxID:   " sb-1 ",
		NodeID:      " node-a ",
		NodeIP:      " 10.0.0.1 ",
		BindingType: " memory_backing ",
		MemoryVol:   " mem-1 ",
		RootfsVol:   " rootfs-1 ",
		SandboxGen:  7,
		AttachedAt:  seen,
		LastSeenAt:  &seen,
		LastError:   " ",
	})

	if info.Status != SnapshotRuntimeRefStatusActive {
		t.Fatalf("Status=%q, want ACTIVE", info.Status)
	}
	if info.SandboxID != "sb-1" || info.SnapshotID != "snap-1" {
		t.Fatalf("unexpected binding identity: %#v", info)
	}
	if info.BindingType != SnapshotRuntimeBindingMemoryBacking {
		t.Fatalf("BindingType=%q, want %q", info.BindingType, SnapshotRuntimeBindingMemoryBacking)
	}
	if info.SandboxGen != 7 {
		t.Fatalf("SandboxGen=%d, want 7", info.SandboxGen)
	}
}

func TestSnapshotRuntimeBindingKeyDefaultsBindingType(t *testing.T) {
	got := snapshotRuntimeBindingKey(" sb-1 ", "")
	want := "sb-1\x00" + SnapshotRuntimeBindingMemoryBacking
	if got != want {
		t.Fatalf("binding key=%q, want %q", got, want)
	}
}
