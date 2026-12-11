// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSelectConvertNodeOnlyXFSOrJFSToCubestor(t *testing.T) {
	nodes := []convertNode{
		{NodeID: "origin", NodeIP: "10.0.0.1"},
		{NodeID: "other", NodeIP: "10.0.0.2"},
	}
	replicas := []convertReplica{
		{NodeID: "other", Status: ReplicaStatusReady},
		{NodeID: "origin", Status: ReplicaStatusReady},
	}
	rng := rand.New(rand.NewSource(1))

	got, err := SelectConvertNode("xfs", "cubestor", "origin", replicas, nodes, rng)
	require.NoError(t, err)
	require.Equal(t, "origin", got.NodeID)

	got, err = SelectConvertNode("juicefs", "cubestor", "origin", nil, nodes, rng)
	require.NoError(t, err)
	require.Equal(t, "origin", got.NodeID)

	got, err = SelectConvertNode("jfs", "cubestor", "missing", nil, nodes, rng)
	require.NoError(t, err)
	require.Contains(t, []string{"origin", "other"}, got.NodeID)

	_, err = SelectConvertNode("xfs", "xfs", "origin", replicas, nodes, nil)
	require.ErrorIs(t, err, ErrConvertSameBackend)
	_, err = SelectConvertNode("xfs", "jfs", "origin", replicas, nodes, nil)
	require.ErrorIs(t, err, ErrConvertUnsupportedBackend)
	_, err = SelectConvertNode("cubestor", "xfs", "origin", nil, nodes, nil)
	require.ErrorIs(t, err, ErrConvertUnsupportedBackend)
	_, err = SelectConvertNode("s3", "cubestor", "origin", nil, nodes, nil)
	require.Error(t, err)

	_, err = SelectConvertNode("xfs", "cubestor", "origin", nil, nodes, rng)
	require.ErrorIs(t, err, ErrConvertNoCompatibleNode)
}
