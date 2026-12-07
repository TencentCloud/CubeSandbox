// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestUpdatePlacementAndListByHost(t *testing.T) {
	setupSpecStore(t)
	ctx := context.Background()
	require.NoError(t, Put(ctx, "sb-a", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
	}, PutOptions{HostID: "node-a", HostIP: "10.0.0.1"}))
	require.NoError(t, Put(ctx, "sb-b", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
	}, PutOptions{HostID: "node-b", HostIP: "10.0.0.2"}))

	rows, err := ListByHost(ctx, "node-a")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "sb-a", rows[0].SandboxID)

	require.NoError(t, UpdatePlacement(ctx, "sb-a", "node-b", "10.0.0.2"))

	rows, err = ListByHost(ctx, "node-a")
	require.NoError(t, err)
	require.Empty(t, rows)
	rows, err = ListByHost(ctx, "node-b")
	require.NoError(t, err)
	require.Len(t, rows, 2)

	placement, err := GetPlacement(ctx, "sb-a")
	require.NoError(t, err)
	require.True(t, placement.Found)
	require.Equal(t, "node-b", placement.HostID)
	require.Equal(t, "10.0.0.2", placement.HostIP)

	missing, err := GetPlacement(ctx, "sb-nope")
	require.NoError(t, err)
	require.False(t, missing.Found)
}

func TestUpdatePlacementMissingRowIsNotAnError(t *testing.T) {
	setupSpecStore(t)
	require.NoError(t, UpdatePlacement(context.Background(), "sb-missing", "node-a", "10.0.0.1"))
}

// TestCanonicalizeStripsCrossNodeMarkers keeps a replayed evacuation request
// from carrying a stale generation into the durable spec.
func TestCanonicalizeStripsCrossNodeMarkers(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationRootfsGeneration:      "7",
			constants.CubeAnnotationRestoreRootfsOnly:     "true",
			constants.CubeAnnotationAppSnapshotTemplateID: "tpl-keep",
		},
	}
	out, err := CanonicalizeRequest(req)
	require.NoError(t, err)
	for _, k := range []string{
		constants.CubeAnnotationRootfsGeneration,
		constants.CubeAnnotationRestoreRootfsOnly,
	} {
		_, present := out.Annotations[k]
		require.Falsef(t, present, "annotation %q must not be persisted", k)
	}
	require.Equal(t, "tpl-keep", out.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
}
