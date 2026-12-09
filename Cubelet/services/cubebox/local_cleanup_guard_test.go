// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
)

func TestLocalCleanUpSkipsLiveSandbox(t *testing.T) {
	api := &fakeCubeboxAPI{
		cb: newCubeboxWithStatusForTest("sb-live-guard", cubeboxstore.Status{}),
	}

	err := (&local{cubeboxManger: api}).CleanUp(context.Background(), &workflow.CleanContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{
			SandboxID: "sb-live-guard",
		},
	})

	require.NoError(t, err)
	require.Equal(t, 1, api.getCalls)
}
