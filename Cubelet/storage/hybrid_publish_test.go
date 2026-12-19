// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func newCubestorStatusTestStore(t *testing.T, id string) *HybridStore {
	t.Helper()
	setupCubestorMetadataTest(t)
	writeCubestorStatusCatalog(t, id, "rootfs")
	store, _ := newFakeCubestorStore(t)
	return store
}

func writeCubestorStatusCatalog(t *testing.T, id, rootfs string) {
	t.Helper()
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendCubestor, &SnapshotCatalogEntry{
		SnapshotID:   id,
		SnapshotPath: SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, id),
		RootfsVol:    rootfs,
		Kind:         CatalogKindRuntimeSnapshot,
	}))
}

func TestCubestorUploadStatusRetriesSharedProbeAfterRestart(t *testing.T) {
	ctx := context.Background()
	const id = "snap-probe"
	store := newCubestorStatusTestStore(t, id)
	cubestorTestImages(t, "rootfs", 8192, store.sharedDir)
	require.NoError(t, publishCubestorMetadata(ctx, id))

	run := store.run
	probes := 0
	store.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		trimmed := cubestorTestArgs(args)
		if len(trimmed) > 0 && trimmed[0] == "info" {
			probes++
			if probes <= 6 {
				return nil, context.DeadlineExceeded
			}
		}
		return run(ctx, cli, args...)
	}

	pub := store.getPublisher()
	synctest.Test(t, func(t *testing.T) {
		// Poll at the same cadence as snapshot.Status. Fast failures should
		// back off to one probe per second, not start another publish.
		for i, delay := range []int{100, 200, 400, 800, 1000, 1000} {
			for elapsed := 0; elapsed < delay; elapsed += 100 {
				st, err := pub.UploadStatus(ctx, id)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Nil(t, st)
				require.Equal(t, i+1, probes)
				require.Empty(t, pub.states)
				time.Sleep(100 * time.Millisecond)
			}
		}
		st, err := pub.UploadStatus(ctx, id)
		require.NoError(t, err)
		require.Equal(t, cow.RemoteStateReady, st.State)
		require.Equal(t, 7, probes)
		require.Empty(t, pub.states)
	})
}

func TestCubestorUploadStatusProbeIsolation(t *testing.T) {
	const id = "snap-probe-a"
	store := newCubestorStatusTestStore(t, id)
	const other = "snap-probe-b"
	writeCubestorStatusCatalog(t, other, "other")
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		probeErr := errors.New("failed to read image")
		calls := 0
		store.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
			calls++
			return nil, probeErr
		}
		pub := store.getPublisher()
		for _, snapshotID := range []string{id, id, other} {
			st, err := pub.UploadStatus(ctx, snapshotID)
			require.ErrorIs(t, err, probeErr)
			require.Nil(t, st)
		}
		require.Equal(t, 2, calls)
		pub.forget(id)
		_, err := pub.UploadStatus(ctx, id)
		require.ErrorIs(t, err, probeErr)
		require.Equal(t, 3, calls, "forgotten snapshots must not inherit a retry delay")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Empty(t, pub.probes, "abandoned probes must expire")
	})
}

func TestCubestorUploadStatusConcurrentProbes(t *testing.T) {
	const id = "snap-probe-join"
	for _, scenario := range []string{"share", "cancel leader", "cancel waiter", "forget"} {
		t.Run(scenario, func(t *testing.T) {
			store := newCubestorStatusTestStore(t, id)
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				probeErr := errors.New("failed to read image")
				calls := 0
				store.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
					calls++
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
						if scenario == "forget" {
							return cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: rootfs not found"), errors.New("exit status 1")
						}
						return nil, probeErr
					}
				}
				pub := store.getPublisher()
				poll := func(ctx context.Context) <-chan error {
					result := make(chan error, 1)
					go func() {
						_, err := pub.UploadStatus(ctx, id)
						result <- err
					}()
					synctest.Wait()
					return result
				}
				first, cancelFirst := context.WithCancel(context.Background())
				defer cancelFirst()
				second, cancelSecond := context.WithCancel(context.Background())
				defer cancelSecond()
				leader := poll(first)
				if scenario == "forget" {
					pub.forget(id)
				}
				waiter := poll(second)
				require.Equal(t, 1, calls)
				switch scenario {
				case "cancel leader":
					cancelFirst()
					require.ErrorIs(t, <-leader, context.Canceled)
					close(release)
					require.ErrorIs(t, <-waiter, probeErr)
					require.Equal(t, 2, calls)
				case "cancel waiter":
					cancelSecond()
					require.ErrorIs(t, <-waiter, context.Canceled)
					close(release)
					require.ErrorIs(t, <-leader, probeErr)
				case "forget":
					close(release)
					require.Error(t, <-leader)
					require.Error(t, <-waiter)
					require.Empty(t, pub.probes)
				default:
					close(release)
					require.ErrorIs(t, <-leader, probeErr)
					require.ErrorIs(t, <-waiter, probeErr)
				}
				require.Empty(t, pub.states)
			})
		})
	}
}

func TestCubestorUploadStatusExplicitPublishWins(t *testing.T) {
	const id = "snap-probe-upload"
	ctx := context.Background()
	store := newCubestorStatusTestStore(t, id)
	cubestorTestImages(t, "rootfs", 8192, store.localDir)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		syncs := 0
		store.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
			trimmed := cubestorTestArgs(args)
			if len(trimmed) > 0 && trimmed[0] == "sync" {
				syncs++
				return nil, errors.New("explicit sync failed")
			}
			<-release
			return cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: rootfs not found"), errors.New("exit status 1")
		}
		pub := store.getPublisher()
		probe := make(chan error, 1)
		go func() {
			_, err := pub.UploadStatus(ctx, id)
			probe <- err
		}()
		synctest.Wait()
		_, err := pub.Upload(ctx, id)
		require.NoError(t, err)
		<-pub.states[id].done
		close(release)
		require.Error(t, <-probe, "a stale probe cannot claim to have restarted publication")
		st, err := pub.UploadStatus(ctx, id)
		require.NoError(t, err)
		require.Equal(t, cow.RemoteStateFailed, st.State)
		require.Contains(t, st.Message, "explicit sync failed")
		require.Equal(t, 1, syncs)
	})
}

func TestCubestorUploadStatusInvalidVolumeRemainsFailed(t *testing.T) {
	setupCubestorMetadataTest(t)
	writeCubestorStatusCatalog(t, "snap-bad", "bad/name")
	store, calls := newFakeCubestorStore(t)
	st, err := store.getPublisher().UploadStatus(context.Background(), "snap-bad")
	require.NoError(t, err)
	require.Equal(t, cow.RemoteStateFailed, st.State)
	require.Empty(t, *calls)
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
