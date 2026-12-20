// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
)

func TestSelectConvertNode(t *testing.T) {
	nodes := []convertNode{
		{NodeID: "origin", NodeIP: "10.0.0.1"},
		{NodeID: "other", NodeIP: "10.0.0.2"},
	}
	replicas := []models.TemplateReplica{
		{NodeID: "other", Status: ReplicaStatusReady},
		{NodeID: "origin", Status: ReplicaStatusReady},
	}

	got, err := selectConvertNode("xfs", "origin", replicas, nodes)
	require.NoError(t, err)
	require.Equal(t, "origin", got.NodeID)

	got, err = selectConvertNode("jfs", "origin", nil, nodes)
	require.NoError(t, err)
	require.Equal(t, "origin", got.NodeID)

	got, err = selectConvertNode("jfs", "missing", nil, nodes)
	require.NoError(t, err)
	require.Contains(t, []string{"origin", "other"}, got.NodeID)

	_, err = selectConvertNode("xfs", "origin", nil, nodes)
	require.ErrorIs(t, err, ErrConvertNoCompatibleNode)
}

func TestNormalizeConvertSource(t *testing.T) {
	src, err := normalizeConvertSource("juicefs")
	require.NoError(t, err)
	require.Equal(t, constants.SnapshotBackendJFS, src)
	_, err = normalizeConvertSource("s3")
	require.Error(t, err)
}

func TestSourcePackageForConvertPrefersOriginThenChosenNode(t *testing.T) {
	node := convertNode{NodeID: "peer"}
	rows := []models.TemplateReplica{
		{NodeID: "other", Status: ReplicaStatusReady, TemplateVariantID: "tpl-a-hf1-other"},
		{NodeID: "origin", Status: ReplicaStatusFailed, TemplateVariantID: "tpl-a-hf1-bad"},
		{NodeID: "origin", Status: ReplicaStatusReady, TemplateVariantID: "tpl-a-hf1-origin"},
		{NodeID: "peer", Status: ReplicaStatusReady, TemplateVariantID: "tpl-a-hf1-peer"},
	}
	check := func(wantID, wantNode string) {
		t.Helper()
		id, origin := sourcePackageForConvert("tpl-a", "origin", node, rows)
		require.Equal(t, wantID, id)
		require.Equal(t, wantNode, origin)
	}
	check("tpl-a-hf1-origin", "origin")
	rows[2].TemplateVariantID = ""
	check("tpl-a-hf1-peer", "peer")
	rows[3].TemplateVariantID = ""
	check("tpl-a-hf1-other", "other")
	rows = nil
	check("tpl-a", "origin")
}

func TestRewriteConvertRequestDropsVariantPolicyAndAlias(t *testing.T) {
	raw := `{"annotations":{"` + constants.CubeAnnotationJFSTemplateVariantPolicy + `":"hf1","` +
		constants.CubeAnnotationJFSTemplateVariantID + `":"tpl-old-hf1-abc","` +
		constants.CubeAnnotationAppSnapshotTemplateAlias + `":"old-alias","` +
		constants.CubeAnnotationStorageBackend + `":"jfs"}}`
	out, err := rewriteConvertRequestJSON(raw, "tpl-new", constants.SnapshotBackendCubestor, "", false)
	require.NoError(t, err)
	require.NotContains(t, out, constants.CubeAnnotationJFSTemplateVariantPolicy)
	require.NotContains(t, out, "tpl-old-hf1-abc")
	require.NotContains(t, out, constants.CubeAnnotationAppSnapshotTemplateAlias)
	require.Contains(t, out, "tpl-new")
}
