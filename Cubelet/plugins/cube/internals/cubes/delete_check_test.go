// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubes

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cdp"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

// TestVMExistPreDeleteUsesPinnedIdentity: a pinned incarnation is judged by
// /proc; an unpinned record falls back to the bare probe.
func TestVMExistPreDeleteUsesPinnedIdentity(t *testing.T) {
	self, err := utils.ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)

	const sandboxID = "sb-delete-identity"
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: sandboxID}}
	cb.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{ID: sandboxID},
		IsPod:    true, // GetStatus reads the pod container's status.
		Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{Pid: uint32(os.Getpid())}),
	})
	cb.Endpoint.Pid = uint32(os.Getpid())

	l := &local{cubeboxStore: cubeboxstore.NewStore(nil)}
	l.cubeboxStore.Add(cb)
	hook := &vmExistDeleteCubeboxChecker{l: l}
	opt := &cdp.DeleteOption{ID: sandboxID, ResourceType: cdp.ResourceDeleteProtectionTypeCubebox}

	t.Run("pinned incarnation alive", func(t *testing.T) {
		cb.Endpoint.PidStartTime = self.StartTime
		err := hook.PreDelete(context.Background(), opt)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "still exists")
	})

	t.Run("pinned incarnation gone", func(t *testing.T) {
		cb.Endpoint.PidStartTime = self.StartTime + 1
		require.NoError(t, hook.PreDelete(context.Background(), opt))
	})

	t.Run("legacy record falls back to the bare probe", func(t *testing.T) {
		cb.Endpoint.PidStartTime = 0
		err := hook.PreDelete(context.Background(), opt)
		require.Error(t, err)
	})
}
