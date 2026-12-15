// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

// fromSnapshotPlacement must forward the snapshot's pinned rootfs format into
// restoreplace.Input, so Decide can exclude nodes that do not support it when
// restoring across nodes. The origin-pinned (non-cross-node) path never calls
// Decide at all, so it has nothing to forward and is not tested here.
func TestFromSnapshotPlacementForwardsRootfsFormat(t *testing.T) {
	origDecide := decideRestorePlacementFn
	t.Cleanup(func() { decideRestorePlacementFn = origDecide })

	var gotFormat string
	decideRestorePlacementFn = func(_ context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		gotFormat = in.RootfsFormat
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "10.0.0.2", CrossNode: true}, nil
	}

	src := &templatecenter.RestoreSource{
		SnapshotID:   "snap-format-1",
		Backend:      constants.SnapshotBackendCubestor,
		RemoteStatus: constants.RemoteStatusReady,
		OriginNodeID: "node-a",
		OriginNodeIP: "10.0.0.1",
		InstanceType: "cubebox",
		RootfsFormat: "erofs",
	}
	_, err := fromSnapshotPlacement(context.Background(), "snap-format-1", nil, src, "cubebox", nil, false)
	require.NoError(t, err)
	require.Equal(t, "erofs", gotFormat, "the snapshot's pinned rootfs format must reach restoreplace.Decide")

	src.RootfsFormat = ""
	_, err = fromSnapshotPlacement(context.Background(), "snap-format-1", nil, src, "cubebox", nil, false)
	require.NoError(t, err)
	require.Empty(t, gotFormat, "an ext4 snapshot must not constrain placement by format")
}
