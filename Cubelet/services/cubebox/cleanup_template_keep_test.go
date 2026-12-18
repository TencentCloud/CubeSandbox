// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func installCleanupTemplateTestHooks(t *testing.T) {
	t.Helper()
	origGet := getLocalSnapshotForFn
	origList := listCubeboxesForTest
	origCow := cleanupIsCowBackend
	origLocal := cleanupTemplateLocalDataFn
	origObj := cleanupObjectsFor
	t.Cleanup(func() {
		getLocalSnapshotForFn = origGet
		listCubeboxesForTest = origList
		cleanupIsCowBackend = origCow
		cleanupTemplateLocalDataFn = origLocal
		cleanupObjectsFor = origObj
	})
	cleanupIsCowBackend = func() bool { return false }
	cleanupObjectsFor = func(context.Context, string, []storage.CowObjectRef) error { return nil }
}

func TestCleanupTemplateKeepsLivePauseAndHonorLiveFalseDeletes(t *testing.T) {
	for _, backend := range []string{"xfs", "cubestor"} {
		t.Run(backend, func(t *testing.T) {
			installCleanupTemplateTestHooks(t)
			snap := "snap-keep-reg-0000000000000001"
			getLocalSnapshotForFn = func(_ context.Context, _, id string) (*storage.SnapshotCatalogEntry, error) {
				return &storage.SnapshotCatalogEntry{SnapshotID: id, Kind: storage.CatalogKindPauseSnapshot}, nil
			}
			live := newCubeboxWithStatusForTest("sb-live-keep", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
			stampPauseSnapshotID(live, snap)
			live.BindRestoreBase(snap)
			listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return []*cubeboxstore.CubeBox{live} }

			deleted := 0
			cleanupTemplateLocalDataFn = func(context.Context, string, string) error {
				deleted++
				return nil
			}

			s := &service{}
			req := &cubebox.CleanupTemplateRequest{
				TemplateID: snap,
				Backend:    backend,
				Objects:    []*cubebox.CowObjectRef{{Name: "n", Kind: "snapshot", Role: "rootfs"}},
			}
			rsp, err := s.cleanupTemplate(context.Background(), req, true)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
			require.Equal(t, 0, deleted, "Master Resume Cleanup of a live pause package must no-op")

			rsp, err = s.cleanupTemplate(context.Background(), req, false)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
			require.Equal(t, 1, deleted, "next Pause / Destroy GC (honorLive=false) must still delete")
		})
	}
}

func TestCleanupTemplateKeepsLiveMemoryOnCatalogMissExceptOwnPauseGC(t *testing.T) {
	installCleanupTemplateTestHooks(t)
	const id = "snap-pause-missing-catalog"
	getLocalSnapshotForFn = func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
		return nil, storage.ErrSnapshotCatalogNotFound
	}
	live := newCubeboxWithStatusForTest("owner", cubeboxstore.Status{StartedAt: 1})
	live.BindRestoreBase(id)
	stampPauseSnapshotID(live, id)
	boxes := []*cubeboxstore.CubeBox{live}
	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return boxes }
	deleted := 0
	cleanupTemplateLocalDataFn = func(context.Context, string, string) error {
		deleted++
		return nil
	}

	s := &service{}
	ctx := context.Background()
	rsp, err := s.CleanupTemplate(ctx, &cubebox.CleanupTemplateRequest{TemplateID: id, Backend: cow.BackendXFS})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.GetRet().GetRetCode())
	require.Zero(t, deleted)

	other := newCubeboxWithStatusForTest("other", cubeboxstore.Status{StartedAt: 1})
	other.BindRollbackBase(id, 2)
	boxes = append(boxes, other)
	require.False(t, s.bestEffortCleanupPauseSnapshot(ctx, "gc", id, cow.BackendXFS))
	require.Zero(t, deleted)

	boxes = boxes[:1]
	require.True(t, s.bestEffortCleanupPauseSnapshot(ctx, "gc", id, cow.BackendXFS))
	require.Equal(t, 1, deleted)
}

func TestCommitKeepsLiveRollbackMemoryUntilNextRestore(t *testing.T) {
	installCleanupTemplateTestHooks(t)
	live := newCubeboxWithStatusForTest("sb", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	live.BindRollbackBase("snap-a", 2)
	live.BindRuntimeBase("snap-b")
	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return []*cubeboxstore.CubeBox{live} }
	labels := toGRPCCubeBox(live, nil).GetLabels()
	require.Equal(t, "snap-a", labels[constants.MasterAnnotationRuntimeRestoreSnapshotID])
	require.Equal(t, "2", labels[constants.MasterAnnotationRuntimeRestoreSnapshotGen])
	require.Empty(t, live.Labels, "listing must not mutate the stored labels")

	getLocalSnapshotForFn = func(_ context.Context, _, id string) (*storage.SnapshotCatalogEntry, error) {
		return &storage.SnapshotCatalogEntry{SnapshotID: id, Kind: storage.CatalogKindRuntimeSnapshot}, nil
	}
	var deleted []string
	cleanupTemplateLocalDataFn = func(_ context.Context, id, _ string) error {
		deleted = append(deleted, id)
		return nil
	}
	s := &service{}
	req := &cubebox.CleanupTemplateRequest{
		TemplateID: "snap-a",
		Backend:    "xfs",
		Objects:    []*cubebox.CowObjectRef{{Name: "a-memory", Kind: "snapshot", Role: "memory"}},
	}
	rsp, err := s.CleanupTemplate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Empty(t, deleted)

	live.BindRollbackBase("snap-b", 3)
	labels = toGRPCCubeBox(live, nil).GetLabels()
	require.Equal(t, "snap-b", labels[constants.MasterAnnotationRuntimeRestoreSnapshotID])
	require.Equal(t, "3", labels[constants.MasterAnnotationRuntimeRestoreSnapshotGen])
	rsp, err = s.CleanupTemplate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, []string{"snap-a"}, deleted)
}

func TestSnapshotRestoreInventorySkipsRetiredAndNonRuntimeBases(t *testing.T) {
	for _, tc := range []struct {
		id     string
		status cubeboxstore.Status
	}{
		{"snap-a", cubeboxstore.Status{FinishedAt: 1}},
		{"snap-a", cubeboxstore.Status{PausedAt: 1}},
		{"tpl-a", cubeboxstore.Status{StartedAt: 1}},
		{"snap-pause", cubeboxstore.Status{StartedAt: 1}},
	} {
		box := newCubeboxWithStatusForTest("sb", tc.status)
		box.BindRestoreBase(tc.id)
		box.Labels = map[string]string{
			constants.MasterAnnotationRuntimeRestoreSnapshotID: "snap-stale",
			constants.MasterAnnotationPauseSnapshotID:          "snap-pause",
		}
		box.Labels[constants.MasterAnnotationRuntimeRestoreSnapshotGen] = "99"
		labels := toGRPCCubeBox(box, nil).GetLabels()
		require.Empty(t, labels[constants.MasterAnnotationRuntimeRestoreSnapshotID])
		require.Empty(t, labels[constants.MasterAnnotationRuntimeRestoreSnapshotGen])
	}
}

func TestCleanupTemplateForgedPauseLabelDoesNotKeep(t *testing.T) {
	installCleanupTemplateTestHooks(t)
	snap := "snap-keep-forged-0000000000001"
	getLocalSnapshotForFn = func(_ context.Context, _, id string) (*storage.SnapshotCatalogEntry, error) {
		return &storage.SnapshotCatalogEntry{SnapshotID: id, Kind: storage.CatalogKindPauseSnapshot}, nil
	}
	attacker := newCubeboxWithStatusForTest("sb-attacker", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	stampPauseSnapshotID(attacker, snap)
	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return []*cubeboxstore.CubeBox{attacker} }

	deleted := 0
	cleanupTemplateLocalDataFn = func(context.Context, string, string) error {
		deleted++
		return nil
	}

	s := &service{}
	req := &cubebox.CleanupTemplateRequest{
		TemplateID: snap,
		Objects:    []*cubebox.CowObjectRef{{Name: "n", Kind: "snapshot", Role: "rootfs"}},
	}
	rsp, err := s.cleanupTemplate(context.Background(), req, true)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, 1, deleted, "forged pause-id Label must not block origin GC of another sandbox's package")
}

func TestCleanupTemplateJFSOnNodeWithoutJFSIsANoop(t *testing.T) {
	installCleanupTemplateTestHooks(t)
	origJFS := cleanupJFSConfigured
	t.Cleanup(func() { cleanupJFSConfigured = origJFS })
	getLocalSnapshotForFn = func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
		return nil, storage.ErrSnapshotCatalogNotFound
	}
	cleanupIsCowBackend = func() bool { return true }
	swept := 0
	cleanupObjectsFor = func(context.Context, string, []storage.CowObjectRef) error {
		swept++
		return storage.ErrJFSNotConfigured
	}
	req := &cubebox.CleanupTemplateRequest{TemplateID: "tpl-shared-0000000000001", Backend: "jfs"}

	cleanupJFSConfigured = func() bool { return false }
	rsp, err := (&service{}).cleanupTemplate(context.Background(), req, true)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Zero(t, swept)

	cleanupJFSConfigured = func() bool { return true }
	rsp, err = (&service{}).cleanupTemplate(context.Background(), req, true)
	require.NoError(t, err)
	require.NotEqual(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
	require.Equal(t, 1, swept)
}

func TestCleanupTemplateCubestorOnNodeWithoutCubestorIsANoop(t *testing.T) {
	installCleanupTemplateTestHooks(t)
	origCubestor := cleanupCubestorConfigured
	t.Cleanup(func() { cleanupCubestorConfigured = origCubestor })
	getLocalSnapshotForFn = func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
		return nil, storage.ErrSnapshotCatalogNotFound
	}
	cleanupIsCowBackend = func() bool { return true }
	swept := 0
	cleanupObjectsFor = func(context.Context, string, []storage.CowObjectRef) error {
		swept++
		return storage.ErrCubestorNotConfigured
	}
	req := &cubebox.CleanupTemplateRequest{TemplateID: "snap-cubestor-0000000000001", Backend: "cubestor"}

	cleanupCubestorConfigured = func() bool { return false }
	rsp, err := (&service{}).cleanupTemplate(context.Background(), req, true)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Zero(t, swept)

	cleanupCubestorConfigured = func() bool { return true }
	rsp, err = (&service{}).cleanupTemplate(context.Background(), req, true)
	require.NoError(t, err)
	require.NotEqual(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
	require.Equal(t, 1, swept)
}
