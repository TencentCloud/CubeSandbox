// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const testMemoryVolume = "tpl-snap-test-memory"

// Use a real fd on a temporary file, with a synthetic device identity.
func memoryStore(t *testing.T) (*HybridStore, *[]string) {
	t.Helper()
	s, calls := newFakeCubestorStore(t)
	path := filepath.Join(t.TempDir(), "dev")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{Name: testMemoryVolume, Instance: s.socketPath, SizeBytes: 8192}, nil
	}
	require.NoError(t, s.loadMemoryDevices(t.TempDir(), time.Minute, nil))
	s.rememberDevice(testMemoryVolume, path)
	t.Cleanup(func() { s.Close(context.Background()) })
	return s, calls
}

func takeRef(t *testing.T, s *HybridStore, owner string) string {
	t.Helper()
	_, refID, err := s.acquireMemory(t.Context(), testMemoryVolume, cowKindSnapshot, owner, "")
	require.NoError(t, err)
	return refID
}

func TestMemoryDeviceIdleTTL(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	a := takeRef(t, s, "a")
	pin := s.memory.get(testMemoryVolume).pin
	require.NotNil(t, pin)
	b := takeRef(t, s, "b")
	require.Same(t, pin, s.memory.get(testMemoryVolume).pin)
	s.releaseMemory(testMemoryVolume, a)
	s.releaseMemory(testMemoryVolume, a)
	require.Error(t, s.DeleteByKind(ctx, testMemoryVolume, cowKindSnapshot))
	require.NoError(t, s.DeactivateByKind(ctx, testMemoryVolume, cowKindSnapshot))
	s.sweepMemory(ctx, time.Now().Add(time.Hour))
	require.Empty(t, *calls)
	s.releaseMemory(testMemoryVolume, b)
	old := s.memory.get(testMemoryVolume)
	s.sweepMemory(ctx, old.idle.Add(59*time.Second))
	require.Empty(t, *calls)
	c := takeRef(t, s, "a")
	s.releaseMemory(testMemoryVolume, a) // late callback for the same sandbox
	require.Len(t, s.memory.get(testMemoryVolume).refs, 1)
	require.NoError(t, s.evictMemory(ctx, testMemoryVolume, old))
	s.releaseMemory(testMemoryVolume, c)
	require.NoError(t, s.evictMemory(ctx, testMemoryVolume, old))
	require.Empty(t, *calls)
	s.sweepMemory(ctx, s.memory.get(testMemoryVolume).idle.Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.Len(t, *calls, 1)
	require.Contains(t, (*calls)[0], "detach --name")
	_, err := pin.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestMemoryDeviceDetachWins(t *testing.T) {
	s, _ := memoryStore(t)
	ctx := t.Context()
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "a"))
	d := s.memory.get(testMemoryVolume)
	entered, proceed := make(chan struct{}), make(chan struct{})
	run := s.run
	s.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "detach" {
			close(entered)
			<-proceed
		}
		return run(ctx, cli, args...)
	}
	done := make(chan error, 2)
	go func() { done <- s.evictMemory(ctx, testMemoryVolume, d) }()
	<-entered
	go func() {
		path, _, err := s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "b", "")
		if path == d.Path {
			err = errors.New("reused detached path")
		}
		done <- err
	}()
	close(proceed)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.Len(t, s.memory.get(testMemoryVolume).refs, 1)
}

func TestMemoryDeviceConcurrentUsers(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			_, refID, err := s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "same", "")
			if err != nil {
				t.Error(err)
				return
			}
			s.sweepMemory(ctx, time.Now())
			s.releaseMemory(testMemoryVolume, refID)
		})
	}
	wg.Wait()
	require.Empty(t, *calls)
	require.Empty(t, s.memory.get(testMemoryVolume).refs)
}

func TestMemoryDeviceRestart(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	takeRef(t, s, "live")
	old := s.memory.get(testMemoryVolume)
	dir := s.memory.dir
	s.runMemorySweep()
	require.NoError(t, s.Close(ctx))
	_, err := old.pin.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, map[string][]string{testMemoryVolume: {"live"}}))
	d := s.memory.get(testMemoryVolume)
	require.Len(t, d.refs, 1)
	require.NotNil(t, d.pin)
	s.sweepMemory(ctx, time.Now().Add(time.Hour))
	require.Empty(t, *calls)
	s.releaseSandboxMemory("live", "")
	require.NoError(t, s.Close(ctx))
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
	require.False(t, s.memory.get(testMemoryVolume).idle.IsZero())
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Len(t, *calls, 1)
	require.NoFileExists(t, filepath.Join(dir, testMemoryVolume))
}

func TestMemoryDeviceCaptureAndPublish(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	path := s.ownedDevice[testMemoryVolume]
	_, err := s.captureMemory(ctx, newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, path, 8192))
	require.NoError(t, err)
	s.sweepMemory(ctx, time.Now().Add(time.Hour))
	require.Empty(t, *calls)
	refID := takeRef(t, s, "vm")
	s.finishMemoryPublish([]string{testMemoryVolume})
	s.sweepMemory(ctx, time.Now().Add(time.Hour))
	require.Empty(t, *calls)
	s.releaseMemory(testMemoryVolume, refID)
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Len(t, *calls, 1)
}

func TestMemoryDeviceChangedIdentityAndRetry(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "a"))
	read := s.readDevice
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		id, err := read(path)
		id.Gen++
		return id, err
	}
	// A changed identity on an idle volume must not run cubestorcli detach,
	// and must retire the stale record instead of looping forever.
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Empty(t, *calls)
	require.Nil(t, s.memory.get(testMemoryVolume))

	// Re-acquire and verify transient detach errors still retry later.
	s.readDevice = read
	s.rememberDevice(testMemoryVolume, filepath.Join(t.TempDir(), "dev2"))
	require.NoError(t, os.WriteFile(s.ownedDevice[testMemoryVolume], nil, 0600))
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "b"))
	run := s.run
	s.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("busy") }
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.NotNil(t, s.memory.get(testMemoryVolume))
	s.run = run
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.True(t, strings.HasPrefix((*calls)[0], "detach"))
}

func TestMemoryDeviceEmergencyEviction(t *testing.T) {
	s, calls := memoryStore(t)
	id := takeRef(t, s, "busy")
	require.False(t, s.evictOldest(t.Context()))
	s.releaseMemory(testMemoryVolume, id)
	require.True(t, s.evictOldest(t.Context()))
	require.Equal(t, []string{"detach --name " + testMemoryVolume}, *calls)
}

func TestMemoryDevicePartialRecovery(t *testing.T) {
	s, calls := memoryStore(t)
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "vm"))
	s.memory.markUncertain(testMemoryVolume)
	s.sweepMemory(t.Context(), time.Now().Add(time.Hour))
	require.False(t, s.evictOldest(t.Context()))
	require.Error(t, s.DeleteByKind(t.Context(), testMemoryVolume, cowKindSnapshot))
	require.Empty(t, *calls)
}

func TestMemoryDevicePrefetchAndFailure(t *testing.T) {
	s, _ := memoryStore(t)
	cfg := makeTestConfig(t)
	cfg.StorageBackend = StorageBackendCow
	l := &local{config: cfg, cowManager: &fakeCowVolumeManager{}, cubestorManager: s}
	seedTestSnapshotCatalogFor(t, cow.BackendCubestor, "snap-test", testMemoryVolume, CowKindSnapshot)
	opts := pauseResumeCreateContext("owner", map[string]string{
		constants.MasterAnnotationRuntimeSnapshotID: "snap-test",
		constants.MasterAnnotationStorageBackend:    cow.BackendCubestor,
	})
	url, abort, err := l.prefetchRestoreMemoryVolURL(t.Context(), opts)
	require.NoError(t, err)
	require.NotEmpty(t, url)
	require.NotNil(t, abort)
	require.Len(t, s.memory.get(testMemoryVolume).refs, 1)
	newer := takeRef(t, s, "owner")
	abort()
	require.Equal(t, map[string]string{newer: "owner"}, s.memory.get(testMemoryVolume).refs)
	s.releaseSandboxMemory("owner", "")
	require.NoError(t, s.DeleteByKind(t.Context(), testMemoryVolume, cowKindSnapshot))
	require.Nil(t, s.memory.get(testMemoryVolume))
}

func TestMemoryDeviceRollback(t *testing.T) {
	s, _ := memoryStore(t)
	prev := localStorage
	t.Cleanup(func() { localStorage = prev })
	localStorage = &local{config: &Config{StorageBackend: StorageBackendCow}, cowManager: &fakeCowVolumeManager{}, cubestorManager: s}
	// Roll back to the same volume. The previous and target refs must
	// remain distinguishable even when their sandbox and volume IDs match.
	old := takeRef(t, s, "vm")
	root := "tpl-snap-test-rootfs"
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		name := testMemoryVolume
		if path == "/dev/nbd9" {
			name = root
		}
		return cubestorDeviceIdentity{Name: name, Instance: s.socketPath, SizeBytes: 8192}, nil
	}
	s.rememberDevice(root, "/dev/nbd9")
	prepare := func() *CowRollbackSnapshotRefs {
		refs, err := ResolveRollbackRefsForSandbox(t.Context(), cow.BackendCubestor, "vm", "snap-test", root, testMemoryVolume, CowKindSnapshot)
		require.NoError(t, err)
		return refs
	}
	prepare().FinishMemory(false, false)
	require.Equal(t, map[string]string{old: "vm"}, s.memory.get(testMemoryVolume).refs)
	prepare().FinishMemory(true, false)
	require.Len(t, s.memory.get(testMemoryVolume).refs, 2)
	prepare().FinishMemory(true, true)
	require.Len(t, s.memory.get(testMemoryVolume).refs, 1)
	require.NotContains(t, s.memory.get(testMemoryVolume).refs, old)
}

func TestMemoryDeviceDynamicTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, calls := memoryStore(t)
		s.runMemorySweep()
		defer s.Close(t.Context())
		synctest.Wait()
		time.Sleep(time.Hour) // empty queue
		a := takeRef(t, s, "vm")
		s.releaseMemory(testMemoryVolume, a)
		synctest.Wait()
		time.Sleep(59 * time.Second)
		b := takeRef(t, s, "vm")
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		require.NotNil(t, s.memory.get(testMemoryVolume))
		s.releaseMemory(testMemoryVolume, b)
		synctest.Wait()
		time.Sleep(time.Minute - time.Nanosecond)
		require.NotNil(t, s.memory.get(testMemoryVolume))
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Len(t, *calls, 1)
		require.Nil(t, s.memory.oldest())
	})
}

func TestMemoryDeviceFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, calls := memoryStore(t)
		m := s.memory
		s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{Name: filepath.Base(path), Instance: s.socketPath, SizeBytes: 8192}, nil
		}
		add := func(name string) {
			id, _ := s.deviceIdentity(name)
			m.replace(name, &memoryDevice{memoryAttachment: memoryAttachment{Binding: id, Path: name}})
		}
		s.runMemorySweep()
		defer s.Close(t.Context())
		add("a")
		time.Sleep(10 * time.Second)
		add("b")
		add("c")
		m.replace("a", nil)
		add("a")
		synctest.Wait()
		require.Equal(t, "b", m.oldest().Binding.Name)
		time.Sleep(59 * time.Second)
		synctest.Wait()
		require.Equal(t, "b", m.oldest().Binding.Name)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, []string{"detach --name b", "detach --name c", "detach --name a"}, *calls)
		require.Nil(t, m.oldest())
	})
}

func TestMemoryDeviceTimerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := memoryStore(t)
		var calls atomic.Int32
		run := s.run
		s.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("transient detach failure")
			}
			return run(ctx, cli, args...)
		}
		refID := takeRef(t, s, "vm")
		s.runMemorySweep()
		defer s.Close(t.Context())
		s.releaseMemory(testMemoryVolume, refID)
		time.Sleep(119 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(1), calls.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load())
		require.Nil(t, s.memory.oldest())
	})
}

func TestMemoryDeviceMatchesCachedControlChange(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	control := ""
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{
			Major:     259,
			Minor:     1,
			SysfsIno:  42,
			Gen:       7,
			Frontend:  "ublk",
			Name:      testMemoryVolume,
			Instance:  s.socketPath,
			Control:   control,
			SizeBytes: 8192,
		}, nil
	}
	s.rememberDevice(testMemoryVolume, s.ownedDevice[testMemoryVolume])

	a := takeRef(t, s, "a")
	// Simulate daemon restart / USER_RECOVERY where the kernel block device
	// identity (major/minor/sysfs_ino/gen/instance) is preserved while control
	// metadata changes.
	control = "/run/cubestor/cubestord.ctl"
	b := takeRef(t, s, "b")
	require.Len(t, s.memory.get(testMemoryVolume).refs, 2)

	dir := s.memory.dir
	require.NoError(t, s.Close(ctx))
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, map[string][]string{testMemoryVolume: {"a", "b"}}))
	require.False(t, s.memory.uncertain[testMemoryVolume])
	require.NotNil(t, s.memory.get(testMemoryVolume))

	// Pre-restart ref IDs cannot release the newly reconstructed refs.
	s.releaseMemory(testMemoryVolume, a)
	s.releaseMemory(testMemoryVolume, b)
	require.Len(t, s.memory.get(testMemoryVolume).refs, 2)
	s.releaseSandboxMemory("a", "")
	s.releaseSandboxMemory("b", "")
	control = ""
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.Len(t, *calls, 1)
}

func TestMemoryDeviceLegacyMissingBindingFallback(t *testing.T) {
	t.Run("untracked_device_passes_through", func(t *testing.T) {
		s, calls := memoryStore(t)
		ctx := t.Context()
		devPath := "/dev/nvme1n1"
		s.forgetDevice(testMemoryVolume)
		s.readDevice = func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{}, errCubestorBindingNotFound
		}
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			*calls = append(*calls, strings.Join(cubestorTestArgs(args), " "))
			if cubestorTestArgs(args)[0] == "devices" {
				return []byte("nvme1n1 size 8192 plugin cubestor name " + testMemoryVolume + "\n"), nil
			}
			return nil, nil
		}

		path, refID, err := s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "vm-legacy", "")
		require.NoError(t, err)
		require.Equal(t, devPath, path)
		require.Empty(t, refID)
		require.Nil(t, s.memory.get(testMemoryVolume))

		vol, err := s.captureMemory(ctx, newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, devPath, 8192))
		require.NoError(t, err)
		require.NotNil(t, vol)
		require.Nil(t, s.memory.get(testMemoryVolume))
		for _, c := range *calls {
			require.False(t, strings.HasPrefix(c, "delete"), "captureMemory must not delete legacy unbacked volume: %v", *calls)
		}
	})

	t.Run("tracked_device_still_rejects_missing_binding", func(t *testing.T) {
		s, _ := memoryStore(t)
		ctx := t.Context()
		takeRef(t, s, "vm-1")
		s.readDevice = func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{}, errCubestorBindingNotFound
		}
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "devices" {
				return []byte("nbd0 size 8192 plugin cubestor name " + testMemoryVolume + "\n"), nil
			}
			return nil, nil
		}
		_, _, err := s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "vm-2", "")
		require.ErrorIs(t, err, errCubestorBindingNotFound)
	})
}

func TestHybridStoreCloneMissingSourceReturnsCowObjectMissing(t *testing.T) {
	s, _ := newFakeCubestorStore(t)
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "prepare" {
			return nil, errors.New("cubestorcli prepare failed: object not found")
		}
		return nil, nil
	}
	_, err := s.cloneWithOptions(t.Context(), "tpl-missing-memory", "tpl-target-memory", cowKindSnapshot, false, CubestorVolumeTypeSnapshot)
	require.ErrorIs(t, err, ErrCowObjectMissing)
}

func TestMemoryDeviceIdleChangedBindingRecovery(t *testing.T) {
	t.Run("trackMemory_adopts_reattached_idle_device_and_rejects_active", func(t *testing.T) {
		s, _ := memoryStore(t)
		ctx := t.Context()
		oldPath := s.ownedDevice[testMemoryVolume]
		newPath := filepath.Join(t.TempDir(), "dev-new")
		require.NoError(t, os.WriteFile(newPath, nil, 0600))

		// Acquire and release so the volume is idle on oldPath (Gen=1).
		tok := takeRef(t, s, "a")
		s.releaseMemory(testMemoryVolume, tok)

		// Old path disconnects; volume is re-attached at newPath (Gen=2).
		require.NoError(t, os.Remove(oldPath))
		s.forgetDevice(testMemoryVolume)
		s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
			if path == oldPath {
				return cubestorDeviceIdentity{}, os.ErrNotExist
			}
			return cubestorDeviceIdentity{Name: testMemoryVolume, Instance: s.socketPath, Gen: 2, SizeBytes: 8192}, nil
		}
		s.rememberDevice(testMemoryVolume, newPath)

		tok2, err := func() (string, error) {
			p, tok, err := s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "b", "")
			require.Equal(t, newPath, p)
			return tok, err
		}()
		require.NoError(t, err)
		require.NotEmpty(t, tok2)
		require.Equal(t, newPath, s.memory.get(testMemoryVolume).Path)
		require.Equal(t, uint64(2), s.memory.get(testMemoryVolume).Binding.Gen)

		// While active (b holds a ref), a changed binding must still be rejected.
		s.readDevice = func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{Name: testMemoryVolume, Instance: s.socketPath, Gen: 3, SizeBytes: 8192}, nil
		}
		_, _, err = s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "c", "")
		require.ErrorContains(t, err, "changed binding")
	})

	t.Run("loadMemoryDevices_cleans_stale_idle_and_protects_stale_active", func(t *testing.T) {
		s, _ := memoryStore(t)
		ctx := t.Context()
		dir := s.memory.dir

		idleVol := testMemoryVolume
		activeVol := "tpl-snap-active-memory"
		activePath := filepath.Join(t.TempDir(), "dev-active")
		require.NoError(t, os.WriteFile(activePath, nil, 0600))
		s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
			name := idleVol
			if path == activePath {
				name = activeVol
			}
			return cubestorDeviceIdentity{Name: name, Instance: s.socketPath, Gen: 1, SizeBytes: 8192}, nil
		}
		s.rememberDevice(idleVol, s.ownedDevice[idleVol])
		s.rememberDevice(activeVol, activePath)

		s.releaseMemory(idleVol, takeRef(t, s, "gone"))
		_, _, err := s.acquireMemory(ctx, activeVol, cowKindSnapshot, "live", "")
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))

		// Both slots now have a different generation.
		read := s.readDevice
		s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
			id, err := read(path)
			id.Gen++
			return id, err
		}
		require.NoError(t, s.loadMemoryDevices(dir, time.Minute, map[string][]string{activeVol: {"live"}}))
		require.False(t, s.memory.uncertain[idleVol], "stale idle record must not be protected")
		require.Nil(t, s.memory.get(idleVol))
		_, statErr := os.Stat(filepath.Join(dir, idleVol))
		require.True(t, os.IsNotExist(statErr), "stale idle record file should be removed")
		require.True(t, s.memory.uncertain[activeVol], "stale active record must remain protected")
	})
}

func TestMemoryDevicePublishFailureAndRestartClearsPublishing(t *testing.T) {
	t.Run("restart_clears_stale_publishing_flag", func(t *testing.T) {
		s, calls := memoryStore(t)
		ctx := t.Context()
		dir := s.memory.dir
		vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
		_, err := s.captureMemory(ctx, vol)
		require.NoError(t, err)
		require.True(t, s.memory.get(testMemoryVolume).publishing)

		require.NoError(t, s.Close(ctx))
		require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
		d := s.memory.get(testMemoryVolume)
		require.NotNil(t, d)
		require.False(t, d.publishing)

		s.sweepMemory(ctx, time.Now().Add(time.Minute))
		require.Nil(t, s.memory.get(testMemoryVolume))
		require.Len(t, *calls, 1)
	})

	t.Run("terminal_publish_failure_clears_publishing_flag", func(t *testing.T) {
		s, calls := memoryStore(t)
		s.publisher = newCubestorPublisher(s)
		ctx := t.Context()
		seedTestSnapshotCatalogFor(t, cow.BackendCubestor, "snap-test", testMemoryVolume, CowKindSnapshot)

		vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
		_, err := s.captureMemory(ctx, vol)
		require.NoError(t, err)
		require.True(t, s.memory.get(testMemoryVolume).publishing)

		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			cmd := cubestorTestArgs(args)
			*calls = append(*calls, strings.Join(cmd, " "))
			if cmd[0] == "sync" {
				return nil, errors.New("shared storage io error")
			}
			return nil, nil
		}
		s.publisher.start("snap-test")
		s.publisher.mu.Lock()
		done := s.publisher.states["snap-test"].done
		s.publisher.mu.Unlock()
		<-done

		d := s.memory.get(testMemoryVolume)
		require.NotNil(t, d)
		require.False(t, d.publishing, "terminal publish error must clear Publishing")

		s.sweepMemory(ctx, time.Now().Add(time.Minute))
		require.Nil(t, s.memory.get(testMemoryVolume))
	})
}

type testRecoveryCubeboxAPI struct {
	emptyCubeboxAPI
	boxes      []*cubeboxstore.CubeBox
	incomplete bool
	uncertain  map[string][]string
}

func (a testRecoveryCubeboxAPI) List() []*cubeboxstore.CubeBox { return a.boxes }
func (a testRecoveryCubeboxAPI) RecoveryStatus() cubes.RecoveryStatus {
	return cubes.RecoveryStatus{Incomplete: a.incomplete, UncertainSandboxes: a.uncertain}
}

func TestMemoryDeviceRecoveryPrunesStaleOwnersAndScopesUnknownOwners(t *testing.T) {
	t.Run("complete_empty_recovery_prunes_orphaned_refs", func(t *testing.T) {
		dir := t.TempDir()
		prevDir := cubestorMemoryDir
		cubestorMemoryDir = dir
		t.Cleanup(func() { cubestorMemoryDir = prevDir })

		s, calls := memoryStore(t)
		ctx := t.Context()
		dev := s.ownedDevice[testMemoryVolume]
		require.NoError(t, s.Close(ctx))
		require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
		s.rememberDevice(testMemoryVolume, dev)
		takeRef(t, s, "crashed-create")
		require.NoError(t, s.Close(ctx))
		*calls = nil

		l := &local{
			config:          &Config{},
			cubestorManager: s,
			cubeboxAPI:      testRecoveryCubeboxAPI{},
		}
		require.NoError(t, l.startCubestorMemory())
		t.Cleanup(func() { _ = s.Close(ctx) })

		d := s.memory.get(testMemoryVolume)
		require.NotNil(t, d)
		require.Empty(t, d.refs, "orphaned ref must be pruned on complete empty recovery")
		s.sweepMemory(ctx, time.Now().Add(time.Minute))
		require.Nil(t, s.memory.get(testMemoryVolume))
		require.Len(t, *calls, 1)
	})

	t.Run("recoverpod_failure_keeps_releasable_owner", func(t *testing.T) {
		dir := t.TempDir()
		prevDir := cubestorMemoryDir
		cubestorMemoryDir = dir
		t.Cleanup(func() { cubestorMemoryDir = prevDir })

		s, calls := newFakeCubestorStore(t)
		ctx := t.Context()
		failedVol := cowTemplateMemoryName("snap-failed")
		otherVol := cowTemplateMemoryName("snap-other")
		failedDev := filepath.Join(t.TempDir(), "dev-failed")
		otherDev := filepath.Join(t.TempDir(), "dev-other")
		require.NoError(t, os.WriteFile(failedDev, nil, 0600))
		require.NoError(t, os.WriteFile(otherDev, nil, 0600))

		s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
			name := failedVol
			if path == otherDev {
				name = otherVol
			}
			return cubestorDeviceIdentity{Name: name, Instance: s.socketPath, SizeBytes: 8192}, nil
		}
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			cmd := cubestorTestArgs(args)
			if cmd[0] == "devices" {
				return []byte(
					"nbd0 size 8192 plugin cubestor name " + failedVol + "\n" +
						"nbd1 size 8192 plugin cubestor name " + otherVol + "\n",
				), nil
			}
			*calls = append(*calls, strings.Join(cmd, " "))
			return nil, nil
		}

		// Simulate a restart after holding refs: failedVol owned by failed sandbox + dead sandbox,
		// otherVol owned only by dead sandbox.
		require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
		s.rememberDevice(failedVol, failedDev)
		s.rememberDevice(otherVol, otherDev)
		_, _, err := s.acquireMemory(ctx, failedVol, cowKindSnapshot, "sb-failed", "")
		require.NoError(t, err)
		_, _, err = s.acquireMemory(ctx, failedVol, cowKindSnapshot, "sb-ghost", "")
		require.NoError(t, err)
		_, _, err = s.acquireMemory(ctx, otherVol, cowKindSnapshot, "sb-ghost", "")
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))

		l := &local{
			config:          &Config{},
			cubestorManager: s,
			cubeboxAPI: testRecoveryCubeboxAPI{
				uncertain: map[string][]string{"sb-failed": {"snap-failed"}},
			},
		}
		require.NoError(t, l.startCubestorMemory())
		t.Cleanup(func() { _ = s.Close(ctx) })

		require.False(t, s.memory.uncertain[failedVol])
		require.False(t, s.memory.uncertain[otherVol], "unrelated volume must not be protected")
		require.Len(t, s.memory.get(failedVol).refs, 1, "failed sandbox ref kept while dead sandbox pruned")
		require.Empty(t, s.memory.get(otherVol).refs, "dead sandbox ref pruned on unrelated volume")

		s.sweepMemory(ctx, time.Now().Add(time.Minute))
		require.NotNil(t, s.memory.get(failedVol))
		require.Nil(t, s.memory.get(otherVol), "unrelated idle volume must still evict normally")
		require.Len(t, *calls, 1)
		s.releaseSandboxMemory("sb-failed", "")
		s.sweepMemory(ctx, time.Now().Add(time.Minute))
		require.Nil(t, s.memory.get(failedVol))
		require.Len(t, *calls, 2)
	})

	t.Run("incomplete_inventory_protects_attachments", func(t *testing.T) {
		dir := t.TempDir()
		prevDir := cubestorMemoryDir
		cubestorMemoryDir = dir
		t.Cleanup(func() { cubestorMemoryDir = prevDir })

		s, calls := memoryStore(t)
		ctx := t.Context()
		dev := s.ownedDevice[testMemoryVolume]
		require.NoError(t, s.Close(ctx))
		require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
		s.rememberDevice(testMemoryVolume, dev)
		takeRef(t, s, "unknown-owner")
		require.NoError(t, s.Close(ctx))

		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			cmd := cubestorTestArgs(args)
			if cmd[0] == "devices" {
				return []byte("nbd0 size 8192 plugin cubestor name " + testMemoryVolume + "\n"), nil
			}
			*calls = append(*calls, strings.Join(cmd, " "))
			return nil, nil
		}

		l := &local{
			config:          &Config{},
			cubestorManager: s,
			cubeboxAPI:      testRecoveryCubeboxAPI{incomplete: true},
		}
		require.NoError(t, l.startCubestorMemory())
		t.Cleanup(func() { _ = s.Close(ctx) })

		require.True(t, s.memory.uncertain[testMemoryVolume])
		require.Empty(t, s.memory.get(testMemoryVolume).refs)
		s.sweepMemory(ctx, time.Now().Add(time.Hour))
		require.Empty(t, *calls)
	})
}

func TestMemoryDeviceBindingReadRetry(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{true: "restart", false: "expiry"}[restart], func(t *testing.T) {
			s, calls := memoryStore(t)
			s.releaseMemory(testMemoryVolume, takeRef(t, s, "sb"))
			dir := s.memory.dir
			read := s.readDevice
			s.readDevice = func(string) (cubestorDeviceIdentity, error) { return cubestorDeviceIdentity{}, syscall.EIO }
			if restart {
				require.NoError(t, s.Close(t.Context()))
				require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
			}
			s.sweepMemory(t.Context(), time.Now().Add(time.Minute))
			require.NotNil(t, s.memory.oldest())
			require.FileExists(t, filepath.Join(dir, testMemoryVolume))
			require.Empty(t, *calls)
			s.readDevice = func(string) (cubestorDeviceIdentity, error) {
				return cubestorDeviceIdentity{}, errCubestorBindingNotFound
			}
			s.sweepMemory(t.Context(), time.Now().Add(time.Minute))
			require.NotNil(t, s.memory.oldest())
			require.Empty(t, *calls)
			s.readDevice = read
			s.sweepMemory(t.Context(), time.Now().Add(time.Minute))
			require.Nil(t, s.memory.get(testMemoryVolume))
			require.Equal(t, []string{"detach --name " + testMemoryVolume}, *calls)
		})
	}
}

func TestMemoryDeviceAttachmentPersistence(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		s, calls := memoryStore(t)
		s.forgetDevice(testMemoryVolume)
		s.memory.dir = filepath.Join(t.TempDir(), "missing")
		_, _, err := s.acquireMemory(t.Context(), testMemoryVolume, cowKindSnapshot, "failed", "")
		require.ErrorContains(t, err, "record memory attachment")
		d := s.memory.oldest()
		require.NotNil(t, d)
		require.Empty(t, d.refs)
		require.Nil(t, d.pin)
		// A failed marker must not turn the second request into unrecorded reuse.
		_, _, err = s.acquireMemory(t.Context(), testMemoryVolume, cowKindSnapshot, "retry", "")
		require.ErrorContains(t, err, "record memory attachment")
		s.sweepMemory(t.Context(), d.idle.Add(time.Minute))
		require.Nil(t, s.memory.get(testMemoryVolume))
		require.Equal(t, []string{"devices", "attach --name " + testMemoryVolume, "detach --name " + testMemoryVolume}, *calls)
	})
	t.Run("reuse_never_rewrites_attachment", func(t *testing.T) {
		s, calls := memoryStore(t)
		a := takeRef(t, s, "live")
		path := filepath.Join(s.memory.dir, testMemoryVolume)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotContains(t, string(data), a)
		require.NotContains(t, string(data), "Users")
		require.NotContains(t, string(data), "Publishing")
		old := s.memory.get(testMemoryVolume)
		s.memory.dir = filepath.Join(t.TempDir(), "missing")
		b := takeRef(t, s, "other")
		require.Same(t, old.pin, s.memory.get(testMemoryVolume).pin)
		s.releaseMemory(testMemoryVolume, b)
		require.Equal(t, map[string]string{a: "live"}, s.memory.get(testMemoryVolume).refs)
		s.sweepMemory(t.Context(), time.Now().Add(time.Hour))
		require.Empty(t, *calls)
	})
}

func TestMemoryDevicePruneBeforeBindingCheck(t *testing.T) {
	s, calls := memoryStore(t)
	takeRef(t, s, "gone")
	dir := s.memory.dir
	require.NoError(t, s.Close(t.Context()))
	read := s.readDevice
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		id, err := read(path)
		id.Gen++
		return id, err
	}
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, map[string][]string{}))
	require.False(t, s.memory.uncertain[testMemoryVolume])
	require.NoFileExists(t, filepath.Join(dir, testMemoryVolume))
	require.Empty(t, *calls)
}

func TestMemoryDeviceRecoveryAddsMissingFailedPodRef(t *testing.T) {
	s, calls := memoryStore(t)
	prev := cubestorMemoryDir
	cubestorMemoryDir = t.TempDir()
	t.Cleanup(func() { cubestorMemoryDir = prev })
	require.NoError(t, s.Close(t.Context()))
	run := s.run
	s.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "devices" {
			return []byte("nbd0 size 8192 plugin cubestor name " + testMemoryVolume + "\n"), nil
		}
		return run(ctx, cli, args...)
	}
	l := &local{config: &Config{}, cubestorManager: s, cubeboxAPI: testRecoveryCubeboxAPI{uncertain: map[string][]string{"failed": {"snap-test"}}}}
	require.NoError(t, l.startCubestorMemory())
	require.False(t, s.memory.uncertain[testMemoryVolume])
	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d)
	require.Len(t, d.refs, 1)
	for _, owner := range d.refs {
		require.Equal(t, "failed", owner)
	}
	s.sweepMemory(t.Context(), time.Now().Add(time.Hour))
	require.Empty(t, *calls)
	s.releaseSandboxMemory("failed", "")
	s.sweepMemory(t.Context(), time.Now().Add(time.Minute))
	require.Len(t, *calls, 1)
}

func TestCubestorMemoryTooSmall(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	_, err := s.CommitTemplateMemory(t.Context(), testMemoryVolume, "test-target", 16384)
	require.ErrorIs(t, err, ErrMemorySnapshotTooSmall)
	require.Contains(t, (*calls)[len(*calls)-1], "delete --dir "+s.sharedDir+" --local-dir "+s.localDir+" --name "+cowTemplateMemoryName("test-target"))
}

// A restart after the pod intent was saved must guard the mapping before the
// shim reports its PID. Prepared rollback protects both possible sources.
func TestMemoryDeviceRecoveryFromCubeStore(t *testing.T) {
	s, calls := memoryStore(t)
	prev := cubestorMemoryDir
	cubestorMemoryDir = s.memory.dir
	t.Cleanup(func() { cubestorMemoryDir = prev })
	ctx := t.Context()
	_, _, err := s.acquireMemory(ctx, testMemoryVolume, cowKindSnapshot, "vm", "custom-snapshot")
	require.NoError(t, err)
	target := cowTemplateMemoryName("snap-next")
	targetPath := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(targetPath, nil, 0600))
	read := s.readDevice
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		id, err := read(path)
		if path == targetPath {
			id.Name = target
		}
		return id, err
	}
	s.rememberDevice(target, targetPath)
	_, _, err = s.acquireMemory(ctx, target, cowKindSnapshot, "vm", "snap-next")
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "vm"}}
	cb.ContainersMap = &cubeboxstore.ContainersMap{}
	cb.BindRestoreBase("custom-snapshot")
	cb.GuardRollbackTarget("snap-next")
	cb.Endpoint.ShimSpawned = true
	l := &local{config: &Config{}, cubestorManager: s, cubeboxAPI: testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{cb}}}
	require.NoError(t, l.startCubestorMemory())
	s.sweepMemory(ctx, time.Now().Add(time.Hour))
	require.Empty(t, *calls, "recorded devices should need neither discovery nor detach")
	for _, name := range []string{target, testMemoryVolume} {
		d := s.memory.get(name)
		require.NotNil(t, d)
		require.NotNil(t, d.pin)
		require.Len(t, d.refs, 1)
	}
	s.releaseSandboxMemory("vm", "")
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Len(t, *calls, 2)
}

func TestMemoryDeviceStaticSlotExpiry(t *testing.T) {
	for _, disconnected := range []bool{true, false} {
		s, calls := memoryStore(t)
		size, ino := "16", uint64(2001)
		binding := "version=1\nfrontend=nbd\ndev=nbd3\nsysfs_ino=2001\nexport=" + testMemoryVolume + "\ninstance=" + s.socketPath + "\ngen=1\n"
		ops := cubestorSysOps{
			statBlockDev: func(string) (uint32, uint32, error) { return 43, 3, nil },
			statSysfsIno: func(string) (uint64, error) { return ino, nil },
			readFile: func(path string) ([]byte, error) {
				if filepath.Base(path) == "size" {
					return []byte(size), nil
				}
				return []byte(binding), nil
			},
		}
		s.readDevice = func(string) (cubestorDeviceIdentity, error) {
			return readCubestorDeviceIdentityWith(ops, "/dev/nbd3")
		}
		path := s.ownedDevice[testMemoryVolume]
		s.rememberDevice(testMemoryVolume, path)
		s.releaseMemory(testMemoryVolume, takeRef(t, s, "vm"))
		size = "invalid"
		s.sweepMemory(t.Context(), time.Now().Add(time.Hour))
		require.NotNil(t, s.memory.get(testMemoryVolume))
		if disconnected {
			size = "0"
		} else {
			size = "16"
			binding = strings.Replace(binding, "ino=2001", "ino=2000", 1)
			s.sweepMemory(t.Context(), time.Now().Add(time.Hour))
			require.NotNil(t, s.memory.get(testMemoryVolume))
			ino = 2002
		}
		s.sweepMemory(t.Context(), time.Now().Add(time.Hour))
		require.Nil(t, s.memory.get(testMemoryVolume))
		require.Empty(t, *calls)
	}
}

func TestMemoryDeviceUploadCatalogFailure(t *testing.T) {
	s, _ := memoryStore(t)
	p := newCubestorPublisher(s)
	vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
	_, err := s.captureMemory(t.Context(), vol)
	require.NoError(t, err)

	p.states["snap-test"] = &cubestorPublishState{}
	_, err = p.Upload(t.Context(), "snap-test")
	require.Error(t, err)
	require.True(t, s.memory.get(testMemoryVolume).publishing)

	delete(p.states, "snap-test")
	_, err = p.Upload(t.Context(), "snap-test")
	require.Error(t, err)
	require.False(t, s.memory.get(testMemoryVolume).idle.IsZero())
}

func TestMemoryDeviceFrontendChange(t *testing.T) {
	s, calls := memoryStore(t)
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "gone"))
	dir := s.memory.dir
	old := s.memory.get(testMemoryVolume)
	require.NoError(t, s.Close(t.Context()))
	s.socketPath = "127.0.0.1:10810"
	// A different endpoint alone cannot prove the old device is gone.
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return old.Binding, nil
	}
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
	require.True(t, s.memory.uncertain[testMemoryVolume])
	require.NoError(t, os.Remove(old.Path))
	s.readDevice = func(string) (cubestorDeviceIdentity, error) { return cubestorDeviceIdentity{}, os.ErrNotExist }
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
	require.False(t, s.memory.uncertain[testMemoryVolume])
	_, err := os.Stat(filepath.Join(dir, testMemoryVolume))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, *calls)
}
