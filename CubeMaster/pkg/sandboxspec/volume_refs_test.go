// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func putSpecWithVolumes(t *testing.T, sandboxID, hostID string, volumes ...string) {
	t.Helper()
	req := &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Annotations:  map[string]string{},
	}
	for _, name := range volumes {
		req.Volumes = append(req.Volumes, &sandboxtypes.Volume{Name: name})
	}
	require.NoError(t, Put(context.Background(), sandboxID, req, PutOptions{HostID: hostID}))
}

func TestUnreferencedVolumeIDs(t *testing.T) {
	setupSpecStore(t)
	ctx := context.Background()
	putSpecWithVolumes(t, "sb-a", "node-a", "vol-a", "vol-b")
	putSpecWithVolumes(t, "sb-b", "node-a", "vol-b")
	putSpecWithVolumes(t, "sb-c", "node-b", "vol-c")

	// vol-b is still referenced; vol-c is not.
	got, err := UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-a", "vol-b", "vol-c", "vol-a"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-c"}, got)

	// Moving sb-a away releases only vol-a.
	require.NoError(t, UpdatePlacement(ctx, "sb-a", "node-b", ""))
	got, err = UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-a", "vol-b"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-a"}, got)

	// An ignored paused spec does not count.
	got, err = UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-b"}, []string{"sb-b"}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-b"}, got)

	// The last live spec releases the shared volume.
	require.NoError(t, UpdatePlacement(ctx, "sb-b", "node-b", ""))
	got, err = UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-b"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-b"}, got)

	empty, err := UnreferencedVolumeIDs(ctx, "", []string{"vol-a"}, nil, nil)
	require.NoError(t, err)
	require.Nil(t, empty)
	empty, err = UnreferencedVolumeIDs(ctx, "node-a", nil, nil, nil)
	require.NoError(t, err)
	require.Nil(t, empty)
}

func TestUnreferencedVolumeIDsIgnoresSelectedVolumes(t *testing.T) {
	setupSpecStore(t)
	ctx := context.Background()
	putSpecWithVolumes(t, "sb-a", "node-a", "vol-a", "vol-b")

	got, err := UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-a", "vol-b"}, nil,
		map[string]map[string]struct{}{"sb-a": {"vol-a": {}}})
	require.NoError(t, err)
	require.Equal(t, []string{"vol-a"}, got)
}

func TestUnreferencedVolumeIDsRequiresStore(t *testing.T) {
	setupSpecStore(t)
	dbMu.Lock()
	orig := db
	db = nil
	dbMu.Unlock()
	t.Cleanup(func() {
		dbMu.Lock()
		db = orig
		dbMu.Unlock()
	})

	_, err := UnreferencedVolumeIDs(context.Background(), "node-a", []string{"vol-a"}, nil, nil)
	require.ErrorIs(t, err, ErrSandboxSpecStoreNotReady)
}
