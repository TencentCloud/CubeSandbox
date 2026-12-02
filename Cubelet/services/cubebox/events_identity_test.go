// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"os"
	"testing"

	eventtypes "github.com/containerd/containerd/api/events"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sandboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/store/sandbox"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestHandleContainerExitReleaseDecisionUsesPinnedIdentity: a live pinned
// incarnation keeps the pid; a gone one clears it.
func TestHandleContainerExitReleaseDecisionUsesPinnedIdentity(t *testing.T) {
	self, err := utils.ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)

	const containerID = "ctr-exit-identity"
	cb := &cubeboxstore.CubeBox{}
	cb.Endpoint = sandboxstore.Endpoint{Pid: uint32(os.Getpid())}

	newContainer := func() *cubeboxstore.Container {
		return &cubeboxstore.Container{
			Metadata:  cubeboxstore.Metadata{ID: containerID},
			IsPod:     true,
			Status:    cubeboxstore.StoreStatus(cubeboxstore.Status{Pid: uint32(os.Getpid()), StartedAt: 1}),
			Container: &fakeDestroyContainer{taskErr: errdefs.ErrNotFound},
		}
	}
	exit := &eventtypes.TaskExit{
		// Unequal IDs skip doPostStop.
		ContainerID: containerID + "-event",
		ID:          containerID,
		Pid:         uint32(os.Getpid()),
		ExitedAt:    timestamppb.Now(),
	}
	newMonitor := func() (*eventMonitor, *fakeCubeboxAPI) {
		mgr := &fakeCubeboxAPI{}
		return &eventMonitor{c: &local{cubeboxManger: mgr}}, mgr
	}

	t.Run("alive identity keeps pid", func(t *testing.T) {
		cb.Endpoint.PidStartTime = self.StartTime
		cntr := newContainer()
		em, mgr := newMonitor()
		require.NoError(t, em.handleContainerExit(context.Background(), exit, cntr, cb))
		assert.Equal(t, uint32(os.Getpid()), cntr.Status.Get().Pid)
		require.Contains(t, mgr.syncIDs, containerID)
	})

	t.Run("gone identity clears pid", func(t *testing.T) {
		cb.Endpoint.PidStartTime = self.StartTime + 1
		cntr := newContainer()
		em, mgr := newMonitor()
		require.NoError(t, em.handleContainerExit(context.Background(), exit, cntr, cb))
		assert.Zero(t, cntr.Status.Get().Pid)
		assert.NotZero(t, cntr.Status.Get().FinishedAt)
		require.Contains(t, mgr.syncIDs, containerID)
	})
}
