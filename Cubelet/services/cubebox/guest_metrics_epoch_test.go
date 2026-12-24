package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type guestMetricsEpochSyncerFake struct {
	err     error
	syncIDs []string
}

func (f *guestMetricsEpochSyncerFake) SyncByID(_ context.Context, id string, _ ...cubes.UpdateCubeboxOpt) error {
	f.syncIDs = append(f.syncIDs, id)
	return f.err
}

func TestBeginAndPersistGuestMetricsEpochPersistsFreshAndRollback(t *testing.T) {
	syncer := &guestMetricsEpochSyncerFake{}
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sandbox"}}
	freshAt := time.Date(2026, time.July, 18, 1, 0, 0, 0, time.UTC)
	require.NoError(t, beginAndPersistGuestMetricsEpoch(
		context.Background(), syncer, cb, cubeboxstore.GuestMetricsEpochFreshCreate, freshAt,
	))
	require.Equal(t, []string{"sandbox"}, syncer.syncIDs)
	require.Equal(t, uint64(1), cb.GuestMetricsEpoch.Generation)
	require.Equal(t, cubeboxstore.GuestMetricsEpochPending, cb.GuestMetricsEpoch.State)

	rollbackAt := freshAt.Add(time.Minute)
	require.NoError(t, beginAndPersistGuestMetricsEpoch(
		context.Background(), syncer, cb, cubeboxstore.GuestMetricsEpochRollback, rollbackAt,
	))
	require.Equal(t, uint64(2), cb.GuestMetricsEpoch.Generation)
	require.Equal(t, cubeboxstore.GuestMetricsEpochRollback, cb.GuestMetricsEpoch.Reason)
	require.Equal(t, rollbackAt, cb.GuestMetricsEpoch.StartedAt)
}

func TestBeginAndPersistGuestMetricsEpochRestoresPreviousEpochOnPersistenceFailure(t *testing.T) {
	startedAt := time.Date(2026, time.July, 18, 1, 0, 0, 0, time.UTC)
	previous := &cubeboxstore.GuestMetricsEpoch{
		Generation: 1,
		StartedAt:  startedAt,
		Reason:     cubeboxstore.GuestMetricsEpochFreshCreate,
		State:      cubeboxstore.GuestMetricsEpochPending,
	}
	cb := &cubeboxstore.CubeBox{
		Metadata:          cubeboxstore.Metadata{ID: "sandbox"},
		GuestMetricsEpoch: previous,
	}
	syncer := &guestMetricsEpochSyncerFake{err: errors.New("metadata store unavailable")}

	err := beginAndPersistGuestMetricsEpoch(
		context.Background(), syncer, cb, cubeboxstore.GuestMetricsEpochRollback, startedAt.Add(time.Minute),
	)
	require.ErrorContains(t, err, "persist guest metrics epoch")
	require.Equal(t, previous, cb.GuestMetricsEpoch)
	require.Equal(t, uint64(1), cb.GuestMetricsEpoch.Generation)
}

func TestBeginFreshGuestMetricsEpochBestEffortKeepsPendingStateOnPersistenceFailure(t *testing.T) {
	startedAt := time.Date(2026, time.July, 18, 1, 0, 0, 0, time.UTC)
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sandbox"}}
	syncer := &guestMetricsEpochSyncerFake{err: errors.New("metadata store unavailable")}

	err := beginFreshGuestMetricsEpochBestEffort(context.Background(), syncer, cb, startedAt)
	require.ErrorContains(t, err, "persist guest metrics epoch")
	require.Equal(t, uint64(1), cb.GuestMetricsEpoch.Generation)
	require.Equal(t, cubeboxstore.GuestMetricsEpochFreshCreate, cb.GuestMetricsEpoch.Reason)
	require.Equal(t, cubeboxstore.GuestMetricsEpochPending, cb.GuestMetricsEpoch.State)
}

func TestPrepareAndPersistRollbackGuestMetricsEpochDoesNotAdvanceBindings(t *testing.T) {
	startedAt := time.Date(2026, time.July, 18, 2, 0, 0, 0, time.UTC)
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sandbox"}}
	cb.BindRuntimeBase("previous")

	require.NoError(t, prepareAndPersistRollbackGuestMetricsEpoch(
		context.Background(), &guestMetricsEpochSyncerFake{}, cb, startedAt, "snap-target",
	))
	require.Equal(t, uint64(1), cb.GuestMetricsEpoch.Generation)
	require.Equal(t, cubeboxstore.GuestMetricsEpochRollback, cb.GuestMetricsEpoch.Reason)
	require.Equal(t, cubeboxstore.GuestMetricsEpochPrepared, cb.GuestMetricsEpoch.State)
	require.Equal(t, "previous", cb.RuntimeBaseID())
	require.Empty(t, cb.RestoreBaseID())
	require.True(t, cb.MayUseMemorySnapshot("snap-target"))
}

func TestPrepareAndPersistRollbackGuestMetricsEpochRestoresPreviousEpochOnFailure(t *testing.T) {
	startedAt := time.Date(2026, time.July, 18, 2, 0, 0, 0, time.UTC)
	previousEpoch := &cubeboxstore.GuestMetricsEpoch{
		Generation: 1,
		StartedAt:  startedAt.Add(-time.Minute),
		Reason:     cubeboxstore.GuestMetricsEpochFreshCreate,
		State:      cubeboxstore.GuestMetricsEpochPending,
	}
	previousLabels := map[string]string{
		constants.MasterAnnotationRuntimeSnapshotID:        "previous-snapshot",
		constants.MasterAnnotationRuntimeRestoreSnapshotID: "previous-restore",
	}
	cb := &cubeboxstore.CubeBox{
		Metadata:          cubeboxstore.Metadata{ID: "sandbox", Labels: previousLabels},
		GuestMetricsEpoch: previousEpoch,
	}

	err := prepareAndPersistRollbackGuestMetricsEpoch(
		context.Background(),
		&guestMetricsEpochSyncerFake{err: errors.New("metadata store unavailable")},
		cb,
		startedAt,
		"snap-target",
	)
	require.ErrorContains(t, err, "persist guest metrics epoch")
	require.Equal(t, previousEpoch, cb.GuestMetricsEpoch)
	require.Equal(t, previousLabels, cb.Labels)
	require.False(t, cb.MayUseMemorySnapshot("snap-target"))
}

func TestActivateAndPersistRollbackGuestMetricsEpochAdvancesBindings(t *testing.T) {
	startedAt := time.Date(2026, time.July, 18, 2, 0, 0, 0, time.UTC)
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sandbox"}}
	cb.BindRuntimeBase("previous")
	require.NoError(t, cb.PrepareRollbackGuestMetricsEpoch(startedAt))
	syncer := &guestMetricsEpochSyncerFake{}

	require.NoError(t, activateAndPersistRollbackGuestMetricsEpoch(context.Background(), syncer, cb, "snapshot", 42, "memfp-v1:rollback-fp"))
	require.Equal(t, cubeboxstore.GuestMetricsEpochPending, cb.GuestMetricsEpoch.State)
	require.Equal(t, "snapshot", cb.RuntimeBaseID())
	require.Equal(t, "snapshot", cb.RestoreBaseID())
	require.Equal(t, uint32(42), cb.RestoreBase().SandboxGen)
	require.Equal(t, "memfp-v1:rollback-fp", cb.RestoreBaseFingerprint())
	require.Equal(t, []string{"sandbox"}, syncer.syncIDs)
}

func TestActivateRollbackGuestMetricsEpochKeepsBackingOnPersistenceFailure(t *testing.T) {
	ctx := context.Background()
	cb := newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{StartedAt: 1})
	cb.BindRollbackBase("snap-old", 41)
	require.NoError(t, prepareAndPersistRollbackGuestMetricsEpoch(
		ctx, &guestMetricsEpochSyncerFake{}, cb, time.Now(), "snap-target",
	))
	previousEpoch := cb.GuestMetricsEpochCopy()
	syncer := &guestMetricsEpochSyncerFake{err: errors.New("metadata store unavailable")}

	err := activateAndPersistRollbackGuestMetricsEpoch(ctx, syncer, cb, "snap-target", 42, "")
	require.ErrorContains(t, err, "persist activated guest metrics epoch")
	require.Equal(t, previousEpoch, cb.GuestMetricsEpochCopy())
	require.Empty(t, cb.RuntimeBaseID())
	require.False(t, cb.MayUseMemorySnapshot("snap-old"))
	labels := toGRPCCubeBox(cb, nil).GetLabels()
	require.Equal(t, "snap-target", labels[constants.MasterAnnotationRuntimeRestoreSnapshotID])
	require.Equal(t, "42", labels[constants.MasterAnnotationRuntimeRestoreSnapshotGen])
	assertRollbackCleanupBlocked(t, cb, "snap-target")
}

func TestPreparedRollbackRecoveryProtectsBothImagesWithoutReportingEither(t *testing.T) {
	cb := newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{StartedAt: 1})
	cb.BindRollbackBase("snap-old", 41)
	require.NoError(t, prepareAndPersistRollbackGuestMetricsEpoch(
		context.Background(), &guestMetricsEpochSyncerFake{}, cb, time.Now(), "snap-target",
	))
	// The last durable record predates the shim response.
	data, err := json.Marshal(cb.DeepCopy())
	require.NoError(t, err)
	recovered := new(cubeboxstore.CubeBox)
	require.NoError(t, json.Unmarshal(data, recovered))
	recovered.ReconcileRecoveredMemoryLineage("")
	require.Empty(t, recovered.RuntimeBaseID())
	require.Empty(t, recovered.RestoreBaseID())
	labels := toGRPCCubeBox(recovered, nil).GetLabels()
	require.NotContains(t, labels, constants.MasterAnnotationRuntimeRestoreSnapshotID)
	require.NotContains(t, labels, constants.MasterAnnotationRuntimeRestoreSnapshotGen)
	assertRollbackCleanupBlocked(t, recovered, "snap-old", "snap-target")

	recovered.BindRollbackBase("snap-next", 43)
	require.False(t, recovered.MayUseMemorySnapshot("snap-old"))
	require.False(t, recovered.MayUseMemorySnapshot("snap-target"))
	require.True(t, recovered.MayUseMemorySnapshot("snap-next"))
}

func assertRollbackCleanupBlocked(t *testing.T, cb *cubeboxstore.CubeBox, ids ...string) {
	t.Helper()
	installCleanupTemplateTestHooks(t)
	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return []*cubeboxstore.CubeBox{cb} }
	getLocalSnapshotForFn = func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
		return nil, storage.ErrSnapshotCatalogNotFound
	}
	cleanupTemplateLocalDataFn = func(context.Context, string, string) error {
		t.Fatal("unexpected cleanup of rollback backing")
		return nil
	}
	for _, id := range ids {
		rsp, err := (&service{}).CleanupTemplate(context.Background(), &cubebox.CleanupTemplateRequest{
			TemplateID: id, Backend: "xfs",
		})
		require.NoError(t, err)
		require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.GetRet().GetRetCode(), id)
	}
}
