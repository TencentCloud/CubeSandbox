package cubebox

import (
	"context"
	"fmt"
	"time"

	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
)

type guestMetricsEpochSyncer interface {
	SyncByID(context.Context, string, ...cubes.UpdateCubeboxOpt) error
}

func beginAndPersistGuestMetricsEpoch(
	ctx context.Context,
	syncer guestMetricsEpochSyncer,
	cb *cubeboxstore.CubeBox,
	reason cubeboxstore.GuestMetricsEpochReason,
	startedAt time.Time,
) error {
	if syncer == nil {
		return fmt.Errorf("guest metrics epoch syncer is required")
	}
	if cb == nil {
		return fmt.Errorf("cubebox is required")
	}
	previous := cb.GuestMetricsEpochCopy()
	if err := cb.BeginGuestMetricsEpoch(reason, startedAt); err != nil {
		return err
	}
	if err := syncer.SyncByID(ctx, cb.ID); err != nil {
		cb.RestoreGuestMetricsEpoch(previous)
		return fmt.Errorf("persist guest metrics epoch for %s: %w", cb.ID, err)
	}
	return nil
}

func beginFreshGuestMetricsEpochBestEffort(
	ctx context.Context,
	syncer guestMetricsEpochSyncer,
	cb *cubeboxstore.CubeBox,
	startedAt time.Time,
) error {
	err := beginAndPersistGuestMetricsEpoch(
		ctx, syncer, cb, cubeboxstore.GuestMetricsEpochFreshCreate, startedAt,
	)
	if err == nil {
		return nil
	}
	if cb == nil {
		return err
	}
	if beginErr := cb.BeginGuestMetricsEpoch(cubeboxstore.GuestMetricsEpochFreshCreate, startedAt); beginErr != nil {
		return fmt.Errorf("%v; keep fresh guest metrics pending in memory: %w", err, beginErr)
	}
	return err
}

func prepareAndPersistRollbackGuestMetricsEpoch(
	ctx context.Context,
	syncer guestMetricsEpochSyncer,
	cb *cubeboxstore.CubeBox,
	startedAt time.Time,
	snapshotID string,
) error {
	if syncer == nil {
		return fmt.Errorf("guest metrics epoch syncer is required")
	}
	if cb == nil {
		return fmt.Errorf("cubebox is required")
	}
	previous := cb.GuestMetricsEpochCopy()
	if err := cb.PrepareRollbackGuestMetricsEpoch(startedAt); err != nil {
		return err
	}
	// Persist the cleanup guard in the same write as Prepared, before the
	// shim can switch images. A failed prepare never dispatches the restore.
	previousLineage := cb.MemoryLineageCopy()
	cb.GuardRollbackTarget(snapshotID)
	if err := syncer.SyncByID(ctx, cb.ID); err != nil {
		cb.RestoreMemoryLineage(previousLineage)
		cb.RestoreGuestMetricsEpoch(previous)
		return fmt.Errorf("persist guest metrics epoch for %s: %w", cb.ID, err)
	}
	return nil
}

func activateAndPersistRollbackGuestMetricsEpoch(
	ctx context.Context,
	syncer guestMetricsEpochSyncer,
	cb *cubeboxstore.CubeBox,
	snapshotID string,
	sandboxGen uint32,
	memoryFingerprint string,
) error {
	if syncer == nil {
		return fmt.Errorf("guest metrics epoch syncer is required")
	}
	if cb == nil {
		return fmt.Errorf("cubebox is required")
	}
	epoch := cb.GuestMetricsEpochCopy()
	if epoch == nil {
		return fmt.Errorf("prepared guest metrics epoch is required")
	}
	previousEpoch := epoch.DeepCopy()
	if err := cb.ActivatePreparedGuestMetricsEpoch(epoch.Generation); err != nil {
		return err
	}
	// The memory fingerprint is stamped at the moment the restore base is
	// rebound: from here on, any capture tier cloning this base re-verifies
	// it, and drift means the snapshot chain is no longer trustworthy.
	cb.BindRollbackBaseWithFingerprint(snapshotID, sandboxGen, memoryFingerprint)
	if err := syncer.SyncByID(ctx, cb.ID); err != nil {
		// The shim already confirmed the restore. Disable soft-dirty capture
		// but keep the actual backing and generation for List and cleanup.
		cb.RestoreGuestMetricsEpochIfCurrent(epoch.Generation, cubeboxstore.GuestMetricsEpochPending, previousEpoch)
		cb.ClearRuntimeBase()
		return fmt.Errorf("persist activated guest metrics epoch for %s: %w", cb.ID, err)
	}
	return nil
}
