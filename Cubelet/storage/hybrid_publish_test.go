// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func newCubestorStatusTestStore(t *testing.T, id string) *HybridStore {
	t.Helper()
	setupCubestorMetadataTest(t)
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendCubestor, &SnapshotCatalogEntry{
		SnapshotID:   id,
		SnapshotPath: SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, id),
		RootfsVol:    "rootfs",
		Kind:         CatalogKindRuntimeSnapshot,
	}))
	store, _ := newFakeCubestorStore(t)
	return store
}

func TestCubestorUploadStatusRetriesSharedProbeAfterRestart(t *testing.T) {
	ctx := context.Background()
	const id = "snap-probe"
	store := newCubestorStatusTestStore(t, id)
	cubestorTestImages(t, "rootfs", 8192, store.sharedDir)
	require.NoError(t, publishCubestorMetadata(ctx, id))

	run := store.run
	timeout := true
	store.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		trimmed := cubestorTestArgs(args)
		if timeout && len(trimmed) > 0 && trimmed[0] == "info" {
			timeout = false
			return nil, context.DeadlineExceeded
		}
		return run(ctx, cli, args...)
	}

	pub := store.getPublisher()
	st, err := pub.UploadStatus(ctx, id)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, st)
	require.Empty(t, pub.states, "an inconclusive probe must not start a publish")

	st, err = pub.UploadStatus(ctx, id)
	require.NoError(t, err)
	require.Equal(t, cow.RemoteStateReady, st.State)
	require.Empty(t, pub.states)
}

func TestCubestorUploadStatusRestartsMissingVolumeAndReportsSyncFailure(t *testing.T) {
	ctx := context.Background()
	const id = "snap-restart"
	store := newCubestorStatusTestStore(t, id)
	cubestorTestImages(t, "rootfs", 8192, store.localDir)
	run := store.run
	store.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		trimmed := cubestorTestArgs(args)
		if len(trimmed) > 0 && trimmed[0] == "sync" {
			return nil, errors.New("injected sync failure")
		}
		return run(ctx, cli, args...)
	}

	pub := store.getPublisher()
	st, err := pub.UploadStatus(ctx, id)
	require.NoError(t, err)
	require.Equal(t, cow.RemoteStateRunning, st.State)
	select {
	case <-pub.states[id].done:
	case <-time.After(5 * time.Second):
		t.Fatal("restarted publish did not finish")
	}

	st, err = pub.UploadStatus(ctx, id)
	require.NoError(t, err)
	require.Equal(t, cow.RemoteStateFailed, st.State)
	require.Contains(t, st.Message, "injected sync failure")
}

func TestCubestorUploadStatusMissingCatalogRemainsFailed(t *testing.T) {
	setupCubestorMetadataTest(t)
	store, _ := newFakeCubestorStore(t)
	st, err := store.getPublisher().UploadStatus(context.Background(), "snap-no-catalog")
	require.NoError(t, err)
	require.Equal(t, cow.RemoteStateFailed, st.State)
	require.Contains(t, st.Message, ErrSnapshotCatalogNotFound.Error())
}
