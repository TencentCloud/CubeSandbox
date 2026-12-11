// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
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

func TestSourcePackageIDUsesReadyVariantOnTheChosenNode(t *testing.T) {
	node := convertNode{NodeID: "origin"}
	rows := []models.TemplateReplica{
		{NodeID: "other", Status: ReplicaStatusReady, TemplateVariantID: "tpl-a-hf1-other"},
		{NodeID: "origin", Status: ReplicaStatusFailed, TemplateVariantID: "tpl-a-hf1-bad"},
		{NodeID: "origin", Status: ReplicaStatusReady, TemplateVariantID: "tpl-a-hf1-origin"},
	}
	require.Equal(t, "tpl-a-hf1-origin", sourcePackageID("tpl-a", node, rows))

	rows[2].TemplateVariantID = ""
	require.Equal(t, "tpl-a-hf1-other", sourcePackageID("tpl-a", node, rows))

	require.Equal(t, "tpl-a", sourcePackageID("tpl-a", node, nil))
}

func TestRewriteConvertRequestDropsVariantPolicyOnCubestor(t *testing.T) {
	raw := `{"annotations":{"` + constants.CubeAnnotationJFSTemplateVariantPolicy + `":"hf1","` +
		constants.CubeAnnotationJFSTemplateVariantID + `":"tpl-old-hf1-abc","` +
		constants.CubeAnnotationStorageBackend + `":"jfs"}}`
	out := rewriteConvertRequestJSON(raw, "tpl-new", constants.SnapshotBackendCubestor, "moved")
	require.NotContains(t, out, constants.CubeAnnotationJFSTemplateVariantPolicy)
	require.NotContains(t, out, "tpl-old-hf1-abc")
	require.Contains(t, out, "tpl-new")

	kept := rewriteConvertRequestJSON(raw, "tpl-old", constants.SnapshotBackendJFS, "")
	require.Contains(t, kept, constants.CubeAnnotationJFSTemplateVariantPolicy)
	require.Contains(t, kept, "tpl-old-hf1-abc")
}
