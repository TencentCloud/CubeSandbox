// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package gc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/processlock"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// gcBoxSwitch returns a missing row until the test installs the live row a
// concurrent resume would save, so the test can tell whether cleanup checked
// before or after the lifecycle lock.
type gcBoxSwitch struct {
	gcBoxStub
	missing atomic.Bool
	cb      *cubeboxstore.CubeBox
}

func (s *gcBoxSwitch) Get(context.Context, string) (*cubeboxstore.CubeBox, error) {
	if s.missing.Load() {
		return nil, utils.ErrorKeyNotFound
	}
	return s.cb, nil
}

func gcLockTestService(t *testing.T, store *local, api *gcBoxSwitch) *gcService {
	t.Helper()
	_, err := config.Init("", true)
	require.NoError(t, err)
	store.cubeboxManger = api
	return &gcService{
		gc: store,
		cleanupFn: func(context.Context, *workflow.CleanContext) error {
			return nil
		},
	}
}

func TestCleanupWaitsForLifecycleLockAndKeepsResumedSandbox(t *testing.T) {
	dir := t.TempDir()
	store := &local{config: &GCConfig{RootPath: dir}}
	require.NoError(t, store.initDb())
	require.NoError(t, store.saveSandBoxInfo(&sandBoxInfo{SandboxID: "sb-resume", Namespace: "default"}))

	api := &gcBoxSwitch{}
	api.missing.Store(true)
	svc := gcLockTestService(t, store, api)
	var cleanupCalls atomic.Int32
	svc.cleanupFn = func(context.Context, *workflow.CleanContext) error {
		cleanupCalls.Add(1)
		return nil
	}

	started := make(chan struct{})
	svc.cleanupOneStarted = func() { close(started) }

	// Simulate a resume that holds the lifecycle lock and has not saved its
	// row yet.
	unlock := processlock.Locks.Lock("sb-resume")
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.cleanupOne(context.Background(),
			&sandBoxInfo{SandboxID: "sb-resume", Namespace: "default"},
			&CubeLog.RequestTrace{})
	}()

	<-started
	// The started hook runs before the lock. The fixed path cannot reach
	// allowCleanup while the resume still holds it; the live row below is
	// what a lock-skipping implementation would miss.
	//
	// The positive case (lock free, row missing -> cleanup runs) is covered by
	// TestCleanupRunsWithLockAndMissingRow.

	// The resume saves its live row and releases the lock.
	api.cb = &cubeboxstore.CubeBox{}
	api.cb.ID = "sb-resume"
	api.cb.SandboxID = "sb-resume"
	api.missing.Store(false)
	unlock()
	released = true

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not finish after the lifecycle lock was released")
	}
	require.Zero(t, cleanupCalls.Load(),
		"a live resumed row must not be reclaimed")
	left, err := store.readAll()
	require.NoError(t, err)
	require.Empty(t, left, "the dirty entry should be dropped once the live row is seen")
}

// A pure lock wait that times out must not be accounted as a cleanup failure
// or remove the dirty entry.
func TestCleanupLockTimeoutLeavesDirtyEntry(t *testing.T) {
	dir := t.TempDir()
	store := &local{config: &GCConfig{RootPath: dir}}
	require.NoError(t, store.initDb())
	require.NoError(t, store.saveSandBoxInfo(&sandBoxInfo{SandboxID: "sb-busy", Namespace: "default"}))

	api := &gcBoxSwitch{}
	api.missing.Store(true)
	svc := gcLockTestService(t, store, api)
	var cleanupCalls atomic.Int32
	svc.cleanupFn = func(context.Context, *workflow.CleanContext) error {
		cleanupCalls.Add(1)
		return nil
	}

	unlock := processlock.Locks.Lock("sb-busy")
	defer unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.cleanupOne(ctx,
		&sandBoxInfo{SandboxID: "sb-busy", Namespace: "default"},
		&CubeLog.RequestTrace{})

	require.Zero(t, cleanupCalls.Load())
	left, err := store.readAll()
	require.NoError(t, err)
	require.Len(t, left, 1, "a lock wait timeout must keep the dirty entry")
}

// Once the lock is free, a missing row still proceeds to cleanup.
func TestCleanupRunsWithLockAndMissingRow(t *testing.T) {
	dir := t.TempDir()
	store := &local{config: &GCConfig{RootPath: dir}}
	require.NoError(t, store.initDb())
	require.NoError(t, store.saveSandBoxInfo(&sandBoxInfo{SandboxID: "sb-missing", Namespace: "default"}))

	api := &gcBoxSwitch{}
	api.missing.Store(true)
	svc := gcLockTestService(t, store, api)
	var cleanupCalls atomic.Int32
	svc.cleanupFn = func(context.Context, *workflow.CleanContext) error {
		cleanupCalls.Add(1)
		return nil
	}

	svc.cleanupOne(context.Background(),
		&sandBoxInfo{SandboxID: "sb-missing", Namespace: "default"},
		&CubeLog.RequestTrace{})

	require.Equal(t, int32(1), cleanupCalls.Load())
}
