// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestCheckAndGetContainerAnnotationFirstOnly(t *testing.T) {
	raw := `["damon_reclaim.enabled=Y"]`

	t.Run("first container keeps list", func(t *testing.T) {
		c := &cubebox.ContainerConfig{Annotations: map[string]string{}}
		cnt := &types.Container{
			Resources:   &types.Resource{Mem: "4096Mi"},
			Annotations: map[string]string{constants.CubeAnnotationVMKernelCmdlineAppend: raw},
		}
		// CubeMaster validates/normalizes; CubeShim appends the params and
		// derives the DAMON monitor region when no explicit bounds are supplied.
		require.NoError(t, checkAndGetContainerAnnotation(c, cnt, true))
		assert.JSONEq(t, raw, c.Annotations[constants.CubeAnnotationVMKernelCmdlineAppend])
	})

	t.Run("non-first container rejected", func(t *testing.T) {
		c := &cubebox.ContainerConfig{Annotations: map[string]string{}}
		cnt := &types.Container{
			Resources:   &types.Resource{Mem: "4096Mi"},
			Annotations: map[string]string{constants.CubeAnnotationVMKernelCmdlineAppend: raw},
		}
		err := checkAndGetContainerAnnotation(c, cnt, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be set on the first container")
	})
}

func TestCheckAndGetAnnotationRejectsSandboxLevel(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationVMKernelCmdlineAppend: `["damon_reclaim.enabled=Y"]`,
		},
	}
	err := checkAndGetAnnotation(req, &cubebox.RunCubeSandboxRequest{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be set on the first container")
}
