// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
)

// A cubestor snapshot publishes asynchronously: the RPC returns once the data is
// durable locally, then a background merge copies the local overlay into the
// shared image. Deleting during that window would either fail on the publisher's
// exclusive lock ("cubestorcli ... is in use") or remove a volume mid-copy, so
// delete must refuse until remote_status settles.
func TestDeleteSnapshotRefusesWhileRemotePublishing(t *testing.T) {
	t.Parallel()

	for _, status := range []string{
		constants.RemoteStatusInProgress,
		constants.RemoteStatusPending,
		constants.RemoteStatusRunning,
	} {
		rec := &models.SnapshotRecord{Backend: constants.SnapshotBackendCubestor, RemoteStatus: status}
		err := ensureSnapshotRemoteSettled(rec, "snap-publishing")
		require.Error(t, err, "remote_status=%s must block delete", status)
		require.True(t, errors.Is(err, ErrTemplateAttemptInProgress), "got %v", err)
	}
}

// Once the merge finished the package is complete in the shared image and can be
// deleted normally. A failed publish is also deletable: nothing complete exists
// remotely, so removing the leftovers is the only cleanup path.
func TestDeleteSnapshotAllowsSettledRemoteStates(t *testing.T) {
	t.Parallel()

	for _, status := range []string{
		constants.RemoteStatusReady,
		constants.RemoteStatusFailed,
		"", // rows predating remote tracking
	} {
		rec := &models.SnapshotRecord{Backend: constants.SnapshotBackendCubestor, RemoteStatus: status}
		require.NoError(t, ensureSnapshotRemoteSettled(rec, "snap-settled"),
			"remote_status=%q must allow delete", status)
	}
}

// Backends that keep everything locally (xfs) or upload independent objects (s3)
// have no shared image to protect: the check must not touch them.
func TestDeleteSnapshotRemoteCheckSkipsLocalBackends(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{"", constants.SnapshotBackendXFS, constants.SnapshotBackendS3} {
		rec := &models.SnapshotRecord{Backend: backend, RemoteStatus: constants.RemoteStatusInProgress}
		require.NoError(t, ensureSnapshotRemoteSettled(rec, "snap-local"), "backend=%q", backend)
	}
	require.NoError(t, ensureSnapshotRemoteSettled(nil, "snap-nil"))
}

// jfs publishes into the shared namespace the same way, so it gets the same gate.
func TestDeleteSnapshotRemoteCheckCoversJFS(t *testing.T) {
	t.Parallel()

	rec := &models.SnapshotRecord{Backend: constants.SnapshotBackendJFS, RemoteStatus: constants.RemoteStatusInProgress}
	require.Error(t, ensureSnapshotRemoteSettled(rec, "snap-jfs"))
}

func TestWaitForCubestorSnapshotRemoteSettledWaitsUntilReady(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{constants.SnapshotBackendCubestor, constants.SnapshotBackendJFS} {
		var calls atomic.Int32
		load := func(_ context.Context, _ string) (*models.SnapshotRecord, error) {
			n := calls.Add(1)
			status := constants.RemoteStatusInProgress
			if n >= 3 {
				status = constants.RemoteStatusReady
			}
			return &models.SnapshotRecord{
				Backend:      backend,
				Status:       StatusReady,
				RemoteStatus: status,
			}, nil
		}

		err := waitForCubestorSnapshotRemoteSettledWith(
			context.Background(), "snap-"+backend, load, time.Second, 5*time.Millisecond,
		)
		require.NoError(t, err)
		require.GreaterOrEqual(t, calls.Load(), int32(3), "backend=%s should poll until ready", backend)
	}
}

func TestWaitForCubestorSnapshotRemoteSettledWaitsUntilFailed(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{constants.SnapshotBackendCubestor, constants.SnapshotBackendJFS} {
		var calls atomic.Int32
		load := func(_ context.Context, _ string) (*models.SnapshotRecord, error) {
			n := calls.Add(1)
			status := constants.RemoteStatusInProgress
			if n >= 2 {
				status = constants.RemoteStatusFailed
			}
			return &models.SnapshotRecord{
				Backend:      backend,
				Status:       StatusReady,
				RemoteStatus: status,
			}, nil
		}

		err := waitForCubestorSnapshotRemoteSettledWith(
			context.Background(), "snap-"+backend, load, time.Second, 5*time.Millisecond,
		)
		require.NoError(t, err)
		require.Equal(t, int32(2), calls.Load(), "backend=%s should poll until failed", backend)
	}
}

func TestWaitForCubestorSnapshotRemoteSettledSkipsNonSharedAndCreating(t *testing.T) {
	t.Parallel()

	for _, rec := range []*models.SnapshotRecord{
		{Backend: constants.SnapshotBackendS3, Status: StatusReady, RemoteStatus: constants.RemoteStatusInProgress},
		{Backend: constants.SnapshotBackendXFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusInProgress},
		{Backend: constants.SnapshotBackendCubestor, Status: StatusCreating, RemoteStatus: constants.RemoteStatusInProgress},
		{Backend: constants.SnapshotBackendCubestor, Status: StatusDeleting, RemoteStatus: constants.RemoteStatusInProgress},
		{Backend: constants.SnapshotBackendJFS, Status: StatusCreating, RemoteStatus: constants.RemoteStatusInProgress},
		{Backend: constants.SnapshotBackendJFS, Status: StatusDeleting, RemoteStatus: constants.RemoteStatusInProgress},
	} {
		var calls atomic.Int32
		load := func(_ context.Context, _ string) (*models.SnapshotRecord, error) {
			calls.Add(1)
			return rec, nil
		}
		err := waitForCubestorSnapshotRemoteSettledWith(
			context.Background(), "snap-skip", load, time.Second, 5*time.Millisecond,
		)
		require.NoError(t, err)
		require.Equal(t, int32(1), calls.Load(), "backend=%s status=%s should not poll", rec.Backend, rec.Status)
	}
}

func TestWaitForCubestorSnapshotRemoteSettledRespectsContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	load := func(_ context.Context, _ string) (*models.SnapshotRecord, error) {
		if calls.Add(1) == 2 {
			cancel()
		}
		return &models.SnapshotRecord{
			Backend:      constants.SnapshotBackendCubestor,
			Status:       StatusReady,
			RemoteStatus: constants.RemoteStatusInProgress,
		}, nil
	}

	err := waitForCubestorSnapshotRemoteSettledWith(
		ctx, "snap-cancel", load, time.Second, 5*time.Millisecond,
	)
	require.ErrorIs(t, err, context.Canceled)
}

func TestWaitForCubestorSnapshotRemoteSettledReturnsNilOnTimeoutForLockedCheck(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	load := func(_ context.Context, _ string) (*models.SnapshotRecord, error) {
		calls.Add(1)
		return &models.SnapshotRecord{
			Backend:      constants.SnapshotBackendCubestor,
			Status:       StatusReady,
			RemoteStatus: constants.RemoteStatusInProgress,
		}, nil
	}

	err := waitForCubestorSnapshotRemoteSettledWith(
		context.Background(), "snap-timeout", load, 25*time.Millisecond, 5*time.Millisecond,
	)
	require.NoError(t, err)
	require.GreaterOrEqual(t, calls.Load(), int32(2))
}
