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

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/sandboxlock"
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

func TestCleanupWaitsForLifecycleLockAndKeepsResumedSandbox(t *testing.T) {
	dir := t.TempDir()
	store := &local{config: &GCConfig{RootPath: dir}}
	require.NoError(t, store.initDb())
	require.NoError(t, store.saveSandBoxInfo(&sandBoxInfo{SandboxID: "sb-resume", Namespace: "default"}))

	api := &gcBoxSwitch{}
	api.missing.Store(true)
	store.cubeboxManger = api

	var cleanupCalls atomic.Int32
	svc := &gcService{
		gc:             store,
		lifecycleLocks: sandboxlock.Locks,
		cleanupFn: func(context.Context, *workflow.CleanContext) error {
			cleanupCalls.Add(1)
			return nil
		},
	}

	// Simulate a resume that holds the lifecycle lock and has not saved its
	// row yet.
	unlock := sandboxlock.Locks.Lock("sb-resume")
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

	time.Sleep(100 * time.Millisecond)
	require.Zero(t, cleanupCalls.Load(),
		"cleanup must not check or reclaim while a resume holds the lifecycle lock")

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
