// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const testMemoryVolume = "tpl-snap-test-memory"

func (s *HybridStore) loadMemoryDevices(dir string, ttl time.Duration, owners map[string][]string) error {
	m, err := s.loadDevices(dir, ttl, "memory", owners)
	if err != nil {
		return err
	}
	s.memory = m
	return nil
}

func (s *HybridStore) sweepMemory(ctx context.Context, now time.Time) {
	s.sweepDevices(ctx, s.memory, now)
}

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
	_, _, refID, err := s.acquireMemory(t.Context(), testMemoryVolume, owner, "")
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
	require.NoError(t, s.evictDevice(ctx, s.memory, testMemoryVolume, old))
	s.releaseMemory(testMemoryVolume, c)
	require.NotSame(t, old, s.memory.get(testMemoryVolume))
	require.NoError(t, s.evictDevice(ctx, s.memory, testMemoryVolume, old))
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
	go func() {
		done <- s.evictDevice(ctx, s.memory, testMemoryVolume, d)
	}()
	<-entered
	go func() {
		path, _, _, err := s.acquireMemory(ctx, testMemoryVolume, "b", "")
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
			_, _, refID, err := s.acquireMemory(ctx, testMemoryVolume, "same", "")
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
	oldPin := old.pin
	dir := s.memory.dir
	s.runDeviceSweep(s.memory)
	require.NoError(t, s.Close(ctx))
	require.Nil(t, old.pin)
	_, err := oldPin.Stat()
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
		s.runDeviceSweep(s.memory)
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
		s.runDeviceSweep(s.memory)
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
		s.runDeviceSweep(s.memory)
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
		verifiedPath := s.ownedDevice[testMemoryVolume]
		read := s.readDevice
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

		path, _, refID, err := s.acquireMemory(ctx, testMemoryVolume, "vm-legacy", "")
		require.NoError(t, err)
		require.Equal(t, devPath, path)
		require.NotEmpty(t, refID)
		require.Nil(t, s.memory.get(testMemoryVolume))

		vol, err := s.captureMemory(ctx, newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, devPath, 8192))
		require.NoError(t, err)
		require.NotNil(t, vol)
		require.Nil(t, s.memory.get(testMemoryVolume))
		for _, c := range *calls {
			require.False(t, strings.HasPrefix(c, "delete"), "captureMemory must not delete legacy unbacked volume: %v", *calls)
		}
		s.readDevice = read
		s.rememberDevice(testMemoryVolume, verifiedPath)
		s.releaseMemory(testMemoryVolume, takeRef(t, s, "new"))
		s.sweepMemory(ctx, time.Now().Add(time.Hour))
		require.NotNil(t, s.memory.get(testMemoryVolume))
		s.releaseMemory(testMemoryVolume, refID)
		s.sweepMemory(ctx, time.Now().Add(time.Hour))
		require.Nil(t, s.memory.get(testMemoryVolume))
		require.Empty(t, s.memory.bySandbox)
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
		_, _, _, err := s.acquireMemory(ctx, testMemoryVolume, "vm-2", "")
		require.ErrorIs(t, err, errCubestorBindingNotFound)
	})
}

func TestHybridStoreCloneMissingSourceReturnsCowObjectMissing(t *testing.T) {
	t.Run("prepare_volume_not_found", func(t *testing.T) {
		s, calls := newFakeCubestorStore(t)
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			cmd := cubestorTestArgs(args)
			*calls = append(*calls, strings.Join(cmd, " "))
			if cmd[0] == "prepare" {
				return cubestorTestJSONError(cubestorErrVolumeNotFound, "prepare", "object not found"), errors.New("exit status 1")
			}
			return nil, nil
		}
		_, err := s.cloneWithOptions(t.Context(), "tpl-missing-memory", "tpl-target-memory", cowKindSnapshot, false, false, CubestorVolumeTypeSnapshot)
		require.ErrorIs(t, err, ErrCowObjectMissing)
		require.Contains(t, *calls, "prepare --name tpl-missing-memory --readonly --reclaimable")
	})

	t.Run("clone_source_not_found_with_local_cache", func(t *testing.T) {
		s, calls := newFakeCubestorStore(t)
		require.NoError(t, os.WriteFile(filepath.Join(s.localDir, "tpl-missing-memory"), []byte("local"), 0600))
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			cmd := cubestorTestArgs(args)
			*calls = append(*calls, strings.Join(cmd, " "))
			if cmd[0] == "clone" {
				return cubestorTestJSONError(cubestorErrSourceNotFound, "clone", "source missing in shared"), errors.New("exit status 1")
			}
			return nil, nil
		}
		_, err := s.cloneWithOptions(t.Context(), "tpl-missing-memory", "tpl-target-memory", cowKindSnapshot, false, false, CubestorVolumeTypeSnapshot)
		require.ErrorIs(t, err, ErrCowObjectMissing)
		require.NotContains(t, *calls, "prepare --name tpl-missing-memory --readonly --reclaimable")
		require.Contains(t, *calls, "clone --type snapshot tpl-missing-memory tpl-target-memory")
	})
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
			p, _, tok, err := s.acquireMemory(ctx, testMemoryVolume, "b", "")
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
		_, _, _, err = s.acquireMemory(ctx, testMemoryVolume, "c", "")
		require.ErrorContains(t, err, "changed binding")
	})

	t.Run("loadMemoryDevices_cleans_stale_records", func(t *testing.T) {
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
		_, _, _, err := s.acquireMemory(ctx, activeVol, "live", "")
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
		require.Nil(t, s.memory.get(idleVol))
		require.Nil(t, s.memory.get(activeVol))
		_, statErr := os.Stat(filepath.Join(dir, idleVol))
		require.True(t, os.IsNotExist(statErr), "stale idle record file should be removed")
		_, statErr = os.Stat(filepath.Join(dir, activeVol))
		require.True(t, os.IsNotExist(statErr), "stale active record file should be removed so live discovery can re-adopt")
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
	boxes []*cubeboxstore.CubeBox
}

func (a testRecoveryCubeboxAPI) List() []*cubeboxstore.CubeBox { return a.boxes }

func TestMemoryDeviceRecoveryPrunesStaleOwners(t *testing.T) {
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
	require.Empty(t, d.refs, "orphaned ref must be pruned on empty recovery")
	s.sweepMemory(ctx, time.Now().Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.Len(t, *calls, 1)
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
		_, _, refID, err := s.acquireMemory(t.Context(), testMemoryVolume, "failed", "")
		require.ErrorContains(t, err, "record memory attachment")
		require.Empty(t, refID)
		d := s.memory.oldest()
		require.NotNil(t, d)
		require.Empty(t, d.refs)
		require.Nil(t, d.pin)
		// A failed marker must not turn the second request into unrecorded reuse.
		_, _, _, err = s.acquireMemory(t.Context(), testMemoryVolume, "retry", "")
		require.ErrorContains(t, err, "record memory attachment")
		s.sweepMemory(t.Context(), d.idle.Add(time.Minute))
		require.Nil(t, s.memory.get(testMemoryVolume))
		require.Equal(t, []string{"devices", "attach --readonly --reclaimable --name " + testMemoryVolume, "detach --name " + testMemoryVolume}, *calls)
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
	require.NoFileExists(t, filepath.Join(dir, testMemoryVolume))
	require.Empty(t, *calls)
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
	_, _, _, err := s.acquireMemory(ctx, testMemoryVolume, "vm", "snap-test")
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
	_, _, _, err = s.acquireMemory(ctx, target, "vm", "snap-next")
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "vm"}}
	cb.ContainersMap = &cubeboxstore.ContainersMap{}
	cb.BindRestoreBase("snap-test")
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

	// In-flight publish keeps publishing=true so the running goroutine owns release.
	p.states["snap-test"] = &cubestorPublishState{}
	_, err = p.Upload(t.Context(), "snap-test")
	require.Error(t, err)
	require.True(t, s.memory.get(testMemoryVolume).publishing)

	// A finished cached state has no running goroutine and must release publishing.
	done := make(chan struct{})
	close(done)
	p.states["snap-test"] = &cubestorPublishState{done: done, finished: time.Now()}
	_, err = p.Upload(t.Context(), "snap-test")
	require.Error(t, err)
	require.False(t, s.memory.get(testMemoryVolume).publishing)
	require.False(t, s.memory.get(testMemoryVolume).idle.IsZero())

	// Re-capturing and failing with no state also clears publishing.
	_, err = s.captureMemory(t.Context(), vol)
	require.NoError(t, err)
	require.True(t, s.memory.get(testMemoryVolume).publishing)
	delete(p.states, "snap-test")
	_, err = p.Upload(t.Context(), "snap-test")
	require.Error(t, err)
	require.False(t, s.memory.get(testMemoryVolume).publishing)
	require.False(t, s.memory.get(testMemoryVolume).idle.IsZero())
}

func TestMemoryDeviceFrontendChange(t *testing.T) {
	s, calls := memoryStore(t)
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "gone"))
	dir := s.memory.dir
	old := s.memory.get(testMemoryVolume)
	require.NoError(t, s.Close(t.Context()))
	s.socketPath = "127.0.0.1:10810"
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return old.Binding, nil
	}
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, nil))
	require.Nil(t, s.memory.get(testMemoryVolume))
	_, err := os.Stat(filepath.Join(dir, testMemoryVolume))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, *calls)
	// Subsequent acquire on the new endpoint works and expires normally.
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{Name: testMemoryVolume, Instance: s.socketPath, Gen: 2, SizeBytes: 8192}, nil
	}
	ref := takeRef(t, s, "new-vm")
	s.releaseMemory(testMemoryVolume, ref)
	s.sweepMemory(t.Context(), time.Now().Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.Contains(t, *calls, "detach --name "+testMemoryVolume)
}

func TestMemoryDeviceAcquirePolicyFlags(t *testing.T) {
	t.Run("missing_local_cache_requests_readonly_and_reclaimable", func(t *testing.T) {
		s, calls := memoryStore(t)
		s.forgetDevice(testMemoryVolume)

		_, _, refID, err := s.acquireMemory(t.Context(), testMemoryVolume, "sb-cold", "")
		require.NoError(t, err)
		require.NotEmpty(t, refID)
		require.Contains(t, *calls, "attach --readonly --reclaimable --name "+testMemoryVolume)
	})

	t.Run("existing_local_cache_omits_policy_flags", func(t *testing.T) {
		s, calls := memoryStore(t)
		s.forgetDevice(testMemoryVolume)
		cubestorTestImages(t, testMemoryVolume, 8192, s.localDir)

		_, _, refID, err := s.acquireMemory(t.Context(), testMemoryVolume, "sb-warm", "")
		require.NoError(t, err)
		require.NotEmpty(t, refID)
		require.Contains(t, *calls, "attach --name "+testMemoryVolume)
		for _, c := range *calls {
			require.NotContains(t, c, "--readonly")
			require.NotContains(t, c, "--reclaimable")
		}
	})

	t.Run("detach_export_ignores_structured_device_not_attached", func(t *testing.T) {
		s, _ := memoryStore(t)
		s.releaseMemory(testMemoryVolume, takeRef(t, s, "sb-detach"))
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "detach" {
				return cubestorTestJSONError(cubestorErrDeviceNotAttached, "detach", "no attached device"), errors.New("exit status 1")
			}
			return nil, nil
		}
		s.sweepMemory(t.Context(), time.Now().Add(time.Minute))
		require.Nil(t, s.memory.get(testMemoryVolume))
	})
}

func withCubestorMemoryDir(t *testing.T, dir string) {
	t.Helper()
	prev := cubestorMemoryDir
	cubestorMemoryDir = dir
	t.Cleanup(func() { cubestorMemoryDir = prev })
}

func addIdleMemoryVolume(t *testing.T, s *HybridStore, name, owner string) {
	t.Helper()
	dev := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(dev, nil, 0600))
	prevRead := s.readDevice
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		if path == dev {
			return cubestorDeviceIdentity{Name: name, Instance: s.socketPath, SizeBytes: 8192}, nil
		}
		return prevRead(path)
	}
	s.rememberDevice(name, dev)
	_, _, ref, err := s.acquireMemory(t.Context(), name, owner, "")
	require.NoError(t, err)
	s.releaseMemory(name, ref)
}

func waitForNameLockWaiter(t *testing.T, s *HybridStore, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.nameLocks.mu.Lock()
		defer s.nameLocks.mu.Unlock()
		entry := s.nameLocks.locks[name]
		return entry != nil && entry.refs >= 2
	}, time.Second, time.Millisecond, "timed out waiting for goroutine to block on nameLock %s", name)
}

func TestStartCubestorMemoryFailureCleanup(t *testing.T) {
	t.Run("list_devices_failure_does_not_block_startup", func(t *testing.T) {
		s, _ := memoryStore(t)
		withCubestorMemoryDir(t, s.memory.dir)
		ctx := t.Context()
		takeRef(t, s, "live")
		require.NoError(t, s.Close(ctx))

		var failList atomic.Bool
		failList.Store(true)
		baseRun := s.run
		s.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "devices" && failList.Load() {
				return nil, errors.New("daemon unavailable")
			}
			return baseRun(ctx, cli, args...)
		}

		cb := &cubeboxstore.CubeBox{
			Metadata:      cubeboxstore.Metadata{ID: "live"},
			ContainersMap: &cubeboxstore.ContainersMap{},
		}
		cb.BindRestoreBase("snap-test")
		cb2 := &cubeboxstore.CubeBox{
			Metadata:      cubeboxstore.Metadata{ID: "unrecorded"},
			ContainersMap: &cubeboxstore.ContainersMap{},
		}
		cb2.BindRestoreBase("snap-other")

		l := &local{
			config:     &Config{},
			cubeboxAPI: testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{cb, cb2}},
		}
		require.NoError(t, l.startCubestorMemoryFor(s))
		require.NotNil(t, s.memory)
		require.NotNil(t, s.memory.get(testMemoryVolume))
	})

	t.Run("load_dir_failure_leaves_memory_nil", func(t *testing.T) {
		fileAsDir := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(fileAsDir, []byte("x"), 0600))
		withCubestorMemoryDir(t, fileAsDir)

		s, _ := newFakeCubestorStore(t)
		t.Cleanup(func() { _ = s.Close(context.Background()) })
		l := &local{config: &Config{}, cubeboxAPI: testRecoveryCubeboxAPI{}}
		require.Error(t, l.startCubestorMemoryFor(s))
		require.Nil(t, s.memory)
	})
}

func TestMemoryDeviceRecoveryBackendFiltering(t *testing.T) {
	newTestDB := func(t *testing.T) (string, *utils.CubeStore) {
		t.Helper()
		root := t.TempDir()
		db, err := utils.NewCubeStoreExt(filepath.Join(root, "db"), "meta.db", 10, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		require.NoError(t, db.Set(bucketName, stubKeyName, []byte{}))
		return root, db
	}

	writeInfo := func(t *testing.T, db *utils.CubeStore, id string, raw []byte) {
		t.Helper()
		require.NoError(t, db.Set(bucketName, id, raw))
	}

	t.Run("excludes_default_empty_xfs_and_jfs_without_enumerating_devices", func(t *testing.T) {
		root, db := newTestDB(t)
		writeInfo(t, db, "sb-default-xfs", []byte(`{"SandboxID":"sb-default-xfs"}`))
		writeInfo(t, db, "sb-explicit-xfs", []byte(`{"SandboxID":"sb-explicit-xfs","backend":"xfs"}`))
		writeInfo(t, db, "sb-jfs", []byte(`{"SandboxID":"sb-jfs","backend":"jfs"}`))

		s, calls := memoryStore(t)
		withCubestorMemoryDir(t, s.memory.dir)
		s.releaseMemory(testMemoryVolume, takeRef(t, s, "gone"))
		require.NoError(t, s.Close(t.Context()))
		*calls = nil

		// Use the same snapshot ID ("snap-test") as the existing Cubestor volume
		// to verify reflink sandboxes neither trigger `devices` nor pin the Cubestor volume.
		makeBox := func(id, snap string) *cubeboxstore.CubeBox {
			cb := &cubeboxstore.CubeBox{
				Metadata:      cubeboxstore.Metadata{ID: id},
				ContainersMap: &cubeboxstore.ContainersMap{},
			}
			cb.BindRestoreBase(snap)
			return cb
		}
		l := &local{
			config:          &Config{RootPath: root},
			db:              db,
			cubestorManager: s,
			cubeboxAPI: testRecoveryCubeboxAPI{
				boxes: []*cubeboxstore.CubeBox{
					makeBox("sb-default-xfs", "snap-test"),
					makeBox("sb-explicit-xfs", "snap-xfs-only"),
					makeBox("sb-jfs", "snap-jfs-only"),
				},
			},
		}
		require.NoError(t, l.startCubestorMemory())

		require.Empty(t, *calls, "reflink-only sandboxes must not trigger cubestorcli devices")
		require.Empty(t, s.memory.get(testMemoryVolume).refs, "same-named reflink snapshot must not pin Cubestor volume")
	})

	t.Run("preserves_protection_for_missing_malformed_mismatched_unknown_and_skips_dead_exited", func(t *testing.T) {
		root, db := newTestDB(t)
		writeInfo(t, db, "sb-empty-json", []byte(`{}`))
		writeInfo(t, db, "sb-mismatch", []byte(`{"SandboxID":"other","backend":"xfs"}`))
		writeInfo(t, db, "sb-unknown", []byte(`{"SandboxID":"sb-unknown","backend":"weird"}`))
		writeInfo(t, db, "sb-exited-cubestor", []byte(`{"SandboxID":"sb-exited-cubestor","backend":"cubestor"}`))

		s, _ := memoryStore(t)
		withCubestorMemoryDir(t, s.memory.dir)
		s.releaseMemory(testMemoryVolume, takeRef(t, s, "old"))
		require.NoError(t, s.Close(t.Context()))

		makeBox := func(id string, exited bool) *cubeboxstore.CubeBox {
			cb := &cubeboxstore.CubeBox{
				Metadata:      cubeboxstore.Metadata{ID: id},
				ContainersMap: &cubeboxstore.ContainersMap{},
			}
			cb.BindRestoreBase("snap-test")
			if exited {
				cb.ContainersMap.AddContainer(&cubeboxstore.Container{
					Metadata: cubeboxstore.Metadata{ID: id},
					IsPod:    true,
					Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{FinishedAt: time.Now().UnixNano()}),
				})
			}
			return cb
		}
		l := &local{
			config:          &Config{RootPath: root},
			db:              db,
			cubestorManager: s,
			cubeboxAPI: testRecoveryCubeboxAPI{
				boxes: []*cubeboxstore.CubeBox{
					makeBox("sb-missing-db", false),
					makeBox("sb-empty-json", false),
					makeBox("sb-mismatch", false),
					makeBox("sb-unknown", false),
					makeBox("sb-exited-cubestor", true),
				},
			},
		}
		require.NoError(t, l.startCubestorMemory())

		d := s.memory.get(testMemoryVolume)
		require.NotNil(t, d)
		require.Len(t, d.refs, 4, "conservative live cases retain refs while dead EXITED sandbox is skipped")
	})
}

func TestMemoryDeviceSweepFIFOEarlyStop(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	const vol2 = "tpl-snap-second-memory"
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "a"))
	addIdleMemoryVolume(t, s, vol2, "b")

	// Backdate head so only head is due while tail is still fresh.
	now := time.Now()
	s.memory.mu.Lock()
	s.memory.entries[testMemoryVolume].idle = now.Add(-2 * time.Minute)
	s.memory.entries[vol2].idle = now.Add(-10 * time.Second)
	s.memory.mu.Unlock()

	// Failed detach on due head requeues it to the tail without touching non-due vol2.
	failFirst := true
	baseRun := s.run
	s.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "detach" && failFirst {
			failFirst = false
			return nil, errors.New("temporary detach failure")
		}
		return baseRun(ctx, cli, args...)
	}

	s.sweepMemory(ctx, now)
	require.NotNil(t, s.memory.get(testMemoryVolume))
	require.NotNil(t, s.memory.get(vol2))
	require.Equal(t, vol2, s.memory.oldest().Binding.Name, "failed detach must requeue head behind fresh tail")
	require.Empty(t, *calls)

	// Once vol2 reaches TTL, sweep detaches vol2 while stopping before the newly requeued entry.
	s.sweepMemory(ctx, now.Add(55*time.Second))
	require.Nil(t, s.memory.get(vol2))
	require.NotNil(t, s.memory.get(testMemoryVolume))
	require.Equal(t, []string{"detach --name " + vol2}, *calls)
}

func TestMemoryDeviceWarmAcquireReadsIdentityOnce(t *testing.T) {
	s, _ := memoryStore(t)
	// Prime the attachment first.
	ref1 := takeRef(t, s, "prime")
	defer s.releaseMemory(testMemoryVolume, ref1)

	var reads atomic.Int32
	origRead := s.readDevice
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		reads.Add(1)
		return origRead(path)
	}

	ref2 := takeRef(t, s, "warm")
	defer s.releaseMemory(testMemoryVolume, ref2)
	require.Equal(t, int32(1), reads.Load(), "warm acquire must read deviceIdentity only once")
}

func newBenchMemoryStore(b *testing.B) (*HybridStore, string) {
	b.Helper()
	root := b.TempDir()
	localDir := filepath.Join(root, "local")
	sharedDir := filepath.Join(root, "shared")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		b.Fatal(err)
	}
	dev := filepath.Join(root, "dev")
	if err := os.WriteFile(dev, nil, 0o600); err != nil {
		b.Fatal(err)
	}
	s := &HybridStore{
		cubestorCLIPath: "cubestorcli",
		socketPath:      filepath.Join(root, "cubestor.sock"),
		localDir:        localDir,
		sharedDir:       sharedDir,
		timeout:         time.Second,
		readDevice: func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{Name: testMemoryVolume, Instance: filepath.Join(root, "cubestor.sock"), SizeBytes: 8192}, nil
		},
		run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			return nil, fmt.Errorf("unexpected cubestorcli call on warm path: %v", cubestorTestArgs(args))
		},
	}
	if err := s.loadMemoryDevices(filepath.Join(root, "mem"), time.Minute, nil); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close(context.Background()) })
	return s, dev
}

// runWarmAcquireBatch times b.N concurrent batches of len(vols) acquire+release
// operations (each reported ns/op is one full batch of len(vols) goroutines).
func runWarmAcquireBatch(b *testing.B, s *HybridStore, vols []string) {
	b.Helper()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(len(vols))
		for g, v := range vols {
			go func(id int, vol string) {
				defer wg.Done()
				<-start
				_, _, ref, err := s.acquireMemory(b.Context(), vol, fmt.Sprintf("sb-%d", id), "")
				if err != nil {
					b.Errorf("acquireMemory(%s): %v", vol, err)
					return
				}
				if ref == "" {
					b.Errorf("acquireMemory(%s): empty refID", vol)
					return
				}
				s.releaseMemory(vol, ref)
			}(g, v)
		}
		close(start)
		wg.Wait()
	}
}

func BenchmarkMemoryDeviceWarmAcquire(b *testing.B) {
	for _, concurrency := range []int{1, 100, 500, 1000} {
		b.Run(fmt.Sprintf("same_template_batch_c%d", concurrency), func(b *testing.B) {
			s, dev := newBenchMemoryStore(b)
			s.rememberDevice(testMemoryVolume, dev)

			_, _, primeRef, err := s.acquireMemory(b.Context(), testMemoryVolume, "prime", "")
			if err != nil {
				b.Fatal(err)
			}
			defer s.releaseMemory(testMemoryVolume, primeRef)

			vols := make([]string, concurrency)
			for i := range vols {
				vols[i] = testMemoryVolume
			}
			runWarmAcquireBatch(b, s, vols)
		})

		b.Run(fmt.Sprintf("distinct_template_batch_c%d", concurrency), func(b *testing.B) {
			s, dev := newBenchMemoryStore(b)
			vols := make([]string, concurrency)
			devs := make(map[string]string, concurrency)
			for g := range concurrency {
				v := fmt.Sprintf("tpl-snap-%d-memory", g)
				vols[g] = v
				d := fmt.Sprintf("%s-%d", dev, g)
				if err := os.WriteFile(d, nil, 0o600); err != nil {
					b.Fatal(err)
				}
				devs[d] = v
			}
			s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
				return cubestorDeviceIdentity{Name: devs[path], Instance: s.socketPath, SizeBytes: 8192}, nil
			}
			for g, v := range vols {
				s.rememberDevice(v, fmt.Sprintf("%s-%d", dev, g))
			}
			primeRefs := make([]string, concurrency)
			for g, v := range vols {
				_, _, r, err := s.acquireMemory(b.Context(), v, fmt.Sprintf("prime-%d", g), "")
				if err != nil {
					b.Fatal(err)
				}
				primeRefs[g] = r
			}
			defer func() {
				for g, v := range vols {
					s.releaseMemory(v, primeRefs[g])
				}
			}()

			runWarmAcquireBatch(b, s, vols)
		})
	}
}

func BenchmarkMemoryDeviceBulkReleaseSandbox(b *testing.B) {
	for _, count := range []int{100, 500, 1000} {
		b.Run(fmt.Sprintf("batch_refs_%d", count), func(b *testing.B) {
			s, dev := newBenchMemoryStore(b)
			s.rememberDevice(testMemoryVolume, dev)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				for g := range count {
					_, _, _, err := s.acquireMemory(b.Context(), testMemoryVolume, fmt.Sprintf("sb-%d", g), "")
					if err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				for g := range count {
					s.releaseSandboxMemory(fmt.Sprintf("sb-%d", g), "")
				}
			}
		})
	}
}

func TestMemoryDevicePublishCleanupDetachFailureRequeuesIdle(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
	_, err := s.captureMemory(ctx, vol)
	require.NoError(t, err)
	require.True(t, s.memory.get(testMemoryVolume).publishing)

	failDetach := true
	baseRun := s.run
	s.run = func(ctx context.Context, cli string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "detach" && failDetach {
			failDetach = false
			return cubestorTestJSONError(cubestorErrVolumeBusy, "detach", "busy"), errors.New("exit status 1")
		}
		return baseRun(ctx, cli, args...)
	}

	err = s.DeleteByKind(ctx, testMemoryVolume, cowKindVolume)
	require.Error(t, err)
	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d)
	require.False(t, d.publishing, "failed cleanup detach must not strand publishing=true")
	require.False(t, d.idle.IsZero(), "volume with no refs must enter idle queue for TTL retry")

	s.sweepMemory(ctx, d.idle.Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.Equal(t, []string{"detach --name " + testMemoryVolume}, *calls)
}

func TestMemoryDeviceUploadErrorDoesNotHoldGlobalPublisherLockAcrossVolumeLock(t *testing.T) {
	s, _ := memoryStore(t)
	ctx := t.Context()
	p := newCubestorPublisher(s)
	vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
	_, err := s.captureMemory(ctx, vol)
	require.NoError(t, err)

	// Pre-populate a ready state for another snapshot.
	otherDone := make(chan struct{})
	close(otherDone)
	p.states["snap-other"] = &cubestorPublishState{done: otherDone, started: time.Now(), finished: time.Now()}

	// Hold the per-volume write lock so Upload's finishMemoryPublish must wait.
	unlock := s.nameLocks.lock(testMemoryVolume)
	uploadDone := make(chan error, 1)
	go func() {
		_, err := p.Upload(ctx, "snap-test")
		uploadDone <- err
	}()
	waitForNameLockWaiter(t, s, testMemoryVolume)

	// UploadStatus for another snapshot must not block on p.mu.
	statusDone := make(chan error, 1)
	go func() {
		st, err := p.UploadStatus(ctx, "snap-other")
		if err == nil && st.State != cow.RemoteStateReady {
			err = fmt.Errorf("unexpected state %s", st.State)
		}
		statusDone <- err
	}()
	select {
	case err := <-statusDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		unlock()
		t.Fatal("UploadStatus blocked on global publisher lock while another volume lock was held")
	}

	unlock()
	require.Error(t, <-uploadDone)
	require.False(t, s.memory.get(testMemoryVolume).publishing)
}

func TestStartCubestorMemorySkipsExitedSandboxes(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	withCubestorMemoryDir(t, t.TempDir())

	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, strings.Join(cubestorTestArgs(args), " "))
		return nil, errors.New("cubestord not started yet")
	}

	exited := &cubeboxstore.CubeBox{
		Metadata:      cubeboxstore.Metadata{ID: "exited-sb"},
		ContainersMap: &cubeboxstore.ContainersMap{},
	}
	exited.ContainersMap.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{ID: "exited-sb"},
		IsPod:    true,
		Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{FinishedAt: time.Now().UnixNano()}),
	})
	exited.BindRestoreBase("snap-exited")

	l := &local{
		config:     &Config{},
		cubeboxAPI: testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{exited}},
	}
	require.NoError(t, l.startCubestorMemoryFor(s))
	require.Empty(t, *calls, "exited sandbox without live shim must not trigger cubestorcli devices")
}

func TestMemoryDeviceBindingNotFoundWithChangedSysfsInoRetiresRecord(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "a"))
	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d)

	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{SysfsIno: d.Binding.SysfsIno + 1}, errCubestorBindingNotFound
	}
	s.sweepMemory(ctx, d.idle.Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume), "non-cubestor device with changed sysfs_ino must retire stale record")
	require.Empty(t, *calls)
}

func TestMemoryDeviceSandboxIndexConsistency(t *testing.T) {
	s, _ := memoryStore(t)
	ctx := t.Context()

	// Acquire two refs for the same sandbox (e.g., same-volume rollback) and
	// one ref for another sandbox.
	r1 := takeRef(t, s, "sb-a")
	r2 := takeRef(t, s, "sb-a")
	r3 := takeRef(t, s, "sb-b")
	require.Len(t, s.memory.bySandbox["sb-a"], 2)
	require.Len(t, s.memory.bySandbox["sb-b"], 1)

	// Keep r2 while releasing r1.
	s.releaseSandboxMemory("sb-a", r2)
	require.Equal(t, map[string]string{r2: testMemoryVolume}, s.memory.bySandbox["sb-a"])
	require.Len(t, s.memory.bySandbox["sb-b"], 1)

	// Restart recovery must rebuild bySandbox so releaseSandboxMemory works after reload.
	dir := s.memory.dir
	require.NoError(t, s.Close(ctx))
	require.NoError(t, s.loadMemoryDevices(dir, time.Minute, map[string][]string{
		testMemoryVolume: {"sb-a", "sb-b"},
	}))
	require.Len(t, s.memory.bySandbox["sb-a"], 1)
	require.Len(t, s.memory.bySandbox["sb-b"], 1)

	s.releaseSandboxMemory("sb-a", "")
	require.NotContains(t, s.memory.bySandbox, "sb-a")
	require.Len(t, s.memory.bySandbox["sb-b"], 1)

	s.releaseSandboxMemory("sb-b", "")
	require.Empty(t, s.memory.bySandbox)
	require.Empty(t, s.memory.get(testMemoryVolume).refs)
	_ = r1
	_ = r3
}

func TestMemoryDeviceLateDiscoveryRetainsLiveOwners(t *testing.T) {
	for _, releaseEarly := range []bool{false, true} {
		t.Run(fmt.Sprintf("releaseBeforeDiscovery=%t", releaseEarly), func(t *testing.T) {
			s, _ := memoryStore(t)
			withCubestorMemoryDir(t, s.memory.dir)
			ctx := t.Context()
			verifiedPath := s.ownedDevice[testMemoryVolume]
			require.NoError(t, s.Close(ctx))
			cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "live"}, ContainersMap: &cubeboxstore.ContainersMap{}}
			cb.ContainersMap.AddContainer(&cubeboxstore.Container{
				Metadata: cubeboxstore.Metadata{ID: cb.ID},
				IsPod:    true,
				Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{StartedAt: time.Now().UnixNano()}),
			})
			cb.BindRestoreBase("snap-test")
			l := &local{config: &Config{}, cubeboxAPI: testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{cb}}}
			run := s.run
			s.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("daemon unavailable") }
			require.NoError(t, l.startCubestorMemoryFor(s))
			s.run = run
			s.rememberDevice(testMemoryVolume, verifiedPath)
			require.Nil(t, s.memory.get(testMemoryVolume))
			if releaseEarly {
				s.releaseSandboxMemory("live", "")
			}
			s.releaseMemory(testMemoryVolume, takeRef(t, s, "second"))
			s.sweepMemory(ctx, time.Now().Add(time.Hour))
			if !releaseEarly {
				require.NotNil(t, s.memory.get(testMemoryVolume), "the first sandbox still uses the device")
				s.releaseSandboxMemory("live", "")
				s.sweepMemory(ctx, time.Now().Add(time.Hour))
			}
			require.Nil(t, s.memory.get(testMemoryVolume))
			require.Empty(t, s.memory.pending)
			require.Empty(t, s.memory.bySandbox)
		})
	}
}

func TestMemoryDevicePendingBlocksDeleteAndDeactivate(t *testing.T) {
	s, calls := memoryStore(t)
	ctx := t.Context()
	s.memory.deferRef(testMemoryVolume, "pending-ref", "sb-live")

	require.NoError(t, s.DeactivateByKind(ctx, testMemoryVolume, cowKindSnapshot))
	require.Empty(t, *calls, "DeactivateByKind must not detach a volume with pending live owners")
	err := s.DeleteByKind(ctx, testMemoryVolume, cowKindSnapshot)
	require.Error(t, err)
	require.Contains(t, err.Error(), "still in use")

	s.releaseSandboxMemory("sb-live", "")
	require.Empty(t, s.memory.pending)
	require.NoError(t, s.DeleteByKind(ctx, testMemoryVolume, cowKindSnapshot))
}

func TestMemoryDeviceRejectsMismatchedSnapshotBeforeAttach(t *testing.T) {
	s, calls := memoryStore(t)
	s.forgetDevice(testMemoryVolume)
	_, _, _, err := s.acquireMemory(t.Context(), testMemoryVolume, "vm", "snap-other")
	require.ErrorContains(t, err, "unexpected cubestor memory volume")
	require.Empty(t, *calls)
	require.Empty(t, s.memory.entries)
	require.Empty(t, s.memory.bySandbox)
}

func TestMemoryDeviceRecoveryExitedUnknownLivenessRetainsRef(t *testing.T) {
	s, _ := memoryStore(t)
	withCubestorMemoryDir(t, s.memory.dir)
	ctx := t.Context()
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "seed"))
	require.NoError(t, s.Close(ctx))

	// A running PID with PidStartTime == 0 reports LivenessUnknown; recovery
	// must fail closed and preserve its memory reference.
	cb := &cubeboxstore.CubeBox{
		Metadata:      cubeboxstore.Metadata{ID: "sb-exited-unknown"},
		ContainersMap: &cubeboxstore.ContainersMap{},
	}
	cb.Endpoint.Pid = uint32(os.Getpid())
	cb.Endpoint.PidStartTime = 0
	cb.ContainersMap.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{ID: cb.ID},
		IsPod:    true,
		Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{FinishedAt: time.Now().UnixNano()}),
	})
	cb.BindRestoreBase("snap-test")

	l := &local{
		config:          &Config{},
		cubestorManager: s,
		cubeboxAPI:      testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{cb}},
	}
	require.NoError(t, l.startCubestorMemory())
	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d)
	require.Len(t, d.refs, 1)
}

func TestMemoryDevicePublishRestartAfterFinishedState(t *testing.T) {
	s, _ := memoryStore(t)
	ctx := t.Context()
	p := newCubestorPublisher(s)
	vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
	_, err := s.captureMemory(ctx, vol)
	require.NoError(t, err)
	require.True(t, s.memory.get(testMemoryVolume).publishing)

	// Simulate an already-finished cached publish state within the 10-minute TTL.
	oldDone := make(chan struct{})
	close(oldDone)
	p.states["snap-test"] = &cubestorPublishState{done: oldDone, started: time.Now().Add(-time.Minute), finished: time.Now()}

	// Starting a new publish must not return early and strand publishing=true.
	p.start("snap-test")
	p.mu.Lock()
	st := p.states["snap-test"]
	p.mu.Unlock()
	require.NotNil(t, st)
	require.NotEqual(t, oldDone, st.done)
	<-st.done

	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d)
	require.False(t, d.publishing, "restarted publish must clear publishing flag")
	require.False(t, d.idle.IsZero())
}

func TestMemoryDeviceTrackConcurrentWithStop(t *testing.T) {
	s, _ := memoryStore(t)
	ctx := t.Context()
	ref := takeRef(t, s, "sb-init")
	s.releaseMemory(testMemoryVolume, ref)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, _, r, err := s.acquireMemory(ctx, testMemoryVolume, fmt.Sprintf("sb-%d", i), "")
			if err == nil && r != "" {
				s.releaseMemory(testMemoryVolume, r)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			s.memory.closePins()
		}
	}()
	wg.Wait()
}

func TestMemoryDeviceConcurrentFinishAndUploadFailure(t *testing.T) {
	t.Run("finish_races_upload_failure", func(t *testing.T) {
		s, _ := memoryStore(t)
		ctx := t.Context()
		p := newCubestorPublisher(s)
		vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)

		for i := 0; i < 50; i++ {
			_, err := s.captureMemory(ctx, vol)
			require.NoError(t, err)

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				s.finishMemoryPublish([]string{"tpl-snap-test-rootfs", testMemoryVolume})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, uploadErr := p.Upload(ctx, "snap-test")
				require.Error(t, uploadErr)
			}()
			close(start)
			wg.Wait()

			s.memory.mu.Lock()
			d := s.memory.entries[testMemoryVolume]
			idleLen := s.memory.idle.Len()
			publishing := d != nil && d.publishing
			idleZero := d == nil || d.idle.IsZero()
			s.memory.mu.Unlock()
			require.NotNil(t, d)
			require.False(t, publishing)
			require.False(t, idleZero)
			require.Equal(t, 1, idleLen, "volume must be enqueued in idle queue exactly once")
		}
	})

	t.Run("active_publish_blocks_upload_failure_release", func(t *testing.T) {
		s, _ := memoryStore(t)
		ctx := t.Context()
		p := newCubestorPublisher(s)
		vol := newCowVolumeWithSize(testMemoryVolume, cowKindVolume, 0, s.ownedDevice[testMemoryVolume], 8192)
		_, err := s.captureMemory(ctx, vol)
		require.NoError(t, err)

		p.mu.Lock()
		p.states["snap-test"] = &cubestorPublishState{done: make(chan struct{}), started: time.Now()}
		p.mu.Unlock()

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, uploadErr := p.Upload(ctx, "snap-test")
				require.Error(t, uploadErr)
			}()
		}
		wg.Wait()

		require.True(t, s.memory.isPublishing(testMemoryVolume), "in-flight publish must keep publishing=true")
		s.memory.mu.Lock()
		require.Equal(t, 0, s.memory.idle.Len())
		s.memory.mu.Unlock()

		s.finishMemoryPublish([]string{testMemoryVolume})
		require.False(t, s.memory.isPublishing(testMemoryVolume))
		s.memory.mu.Lock()
		require.Equal(t, 1, s.memory.idle.Len())
		s.memory.mu.Unlock()
	})
}

func TestMemoryDeviceInitHostSkipsOwnerRecovery(t *testing.T) {
	s, calls := memoryStore(t)
	withCubestorMemoryDir(t, s.memory.dir)
	ctx := t.Context()
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "pre-reset"))
	require.NoError(t, s.Close(ctx))

	cb := &cubeboxstore.CubeBox{
		Metadata:      cubeboxstore.Metadata{ID: "sb-stale"},
		ContainersMap: &cubeboxstore.ContainersMap{},
	}
	cb.ContainersMap.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{ID: cb.ID},
		IsPod:    true,
		Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{StartedAt: time.Now().UnixNano()}),
	})
	cb.BindRestoreBase("snap-test")

	l := &local{
		config:          &Config{},
		cubestorManager: s,
		cubeboxAPI:      testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{cb}},
	}
	require.NoError(t, l.initCubestorMemoryFor(s, false))
	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d, "surviving tmpfs attachment must still load so it can drain via TTL")
	require.Empty(t, d.refs, "InitHost must not create ghost refs from pre-reset cubebox rows")
	require.False(t, d.idle.IsZero())

	s.sweepMemory(ctx, d.idle.Add(time.Minute))
	require.Nil(t, s.memory.get(testMemoryVolume))
	require.Contains(t, *calls, "detach --name "+testMemoryVolume)
}

func TestMemoryDeviceRecoveryExitedLivenessHardening(t *testing.T) {
	self, err := utils.ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)

	makeExited := func(id string, epPid uint32, epStart uint64, shimSpawned bool, statusPid uint32) *cubeboxstore.CubeBox {
		cb := &cubeboxstore.CubeBox{
			Metadata:      cubeboxstore.Metadata{ID: id},
			ContainersMap: &cubeboxstore.ContainersMap{},
		}
		cb.Endpoint.Pid = epPid
		cb.Endpoint.PidStartTime = epStart
		cb.Endpoint.ShimSpawned = shimSpawned
		cb.ContainersMap.AddContainer(&cubeboxstore.Container{
			Metadata: cubeboxstore.Metadata{ID: cb.ID},
			IsPod:    true,
			Status: cubeboxstore.StoreStatus(cubeboxstore.Status{
				Pid:        statusPid,
				FinishedAt: time.Now().UnixNano(),
			}),
		})
		cb.BindRestoreBase("snap-test")
		return cb
	}

	s, _ := memoryStore(t)
	withCubestorMemoryDir(t, s.memory.dir)
	ctx := t.Context()
	s.releaseMemory(testMemoryVolume, takeRef(t, s, "seed"))
	require.NoError(t, s.Close(ctx))

	l := &local{
		config:          &Config{},
		cubestorManager: s,
		cubeboxAPI: testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{
			// Shim spawned before Endpoint.Pid was persisted: must keep ref.
			makeExited("sb-shim-unpersisted", 0, 0, true, 0),
			// Live status PID with Endpoint.Pid unset: must keep ref.
			makeExited("sb-status-pid-live", 0, 0, false, uint32(self.Pid)),
			// Recycled PID with mismatched StartTime on both endpoint and status: must skip.
			makeExited("sb-recycled", uint32(self.Pid), self.StartTime+1, true, uint32(self.Pid)),
		}},
	}
	require.NoError(t, l.startCubestorMemory())

	d := s.memory.get(testMemoryVolume)
	require.NotNil(t, d)
	require.Len(t, d.refs, 2)
	var owners []string
	for _, owner := range d.refs {
		owners = append(owners, owner)
	}
	require.ElementsMatch(t, []string{"sb-shim-unpersisted", "sb-status-pid-live"}, owners)
}

func TestMemoryDeviceAcquireTrimsSnapshotID(t *testing.T) {
	s, _ := memoryStore(t)
	ctx := t.Context()
	_, _, refID, err := s.acquireMemory(ctx, testMemoryVolume, "sb-trim", "  snap-test  ")
	require.NoError(t, err)
	require.NotEmpty(t, refID)
	s.releaseMemory(testMemoryVolume, refID)
}

func TestMemoryDeviceConcurrentCloseRejectsAcquire(t *testing.T) {
	s, calls := memoryStore(t)
	s.runDeviceSweep(s.memory)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Close(t.Context())
		}()
	}
	wg.Wait()
	before := len(*calls)
	_, _, _, err := s.acquireMemory(t.Context(), testMemoryVolume, "sb", "")
	require.ErrorContains(t, err, "pool closed")
	require.Len(t, *calls, before)
}

func TestMemoryDeviceCloseDuringDetach(t *testing.T) {
	s, _ := memoryStore(t)
	ref := takeRef(t, s, "sb")
	s.releaseMemory(testMemoryVolume, ref)
	// Close after detach has started, while it is verifying the binding.
	read := s.readDevice
	s.readDevice = func(path string) (cubestorDeviceIdentity, error) {
		require.NoError(t, s.Close(t.Context()))
		return read(path)
	}
	require.NoError(t, s.DeleteByKind(t.Context(), testMemoryVolume, cowKindVolume))
}
