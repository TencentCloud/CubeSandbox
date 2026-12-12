// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// remoteBuildResultFromPayload is the live-callback parse path (the other is
// remoteBuildResultFromResultJSON, tested in package templatecenter). It must
// accept rootfs_manifest as either a JSON string or a JSON object, and
// reused_diff_ids as a JSON array of strings.
func TestRemoteBuildResultFromPayloadParsesRootfsFieldsManifestAsString(t *testing.T) {
	raw := `{
		"artifact_id": "rfs-payload-1",
		"rootfs_format": "erofs",
		"rootfs_manifest": "{\"format\":\"erofs\"}",
		"reused_diff_ids": ["sha256:aaa", "sha256:bbb", ""]
	}`
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &payload))

	result := remoteBuildResultFromPayload(payload)
	require.Equal(t, "rfs-payload-1", result.ArtifactID)
	require.Equal(t, "erofs", result.RootfsFormat)
	require.Equal(t, `{"format":"erofs"}`, result.RootfsManifest)
	require.Equal(t, []string{"sha256:aaa", "sha256:bbb"}, result.ReusedDiffIDs, "empty strings must be dropped")
}

func TestRemoteBuildResultFromPayloadParsesRootfsManifestAsObject(t *testing.T) {
	raw := `{
		"artifact_id": "rfs-payload-2",
		"rootfs_format": "erofs",
		"rootfs_manifest": {"format": "erofs", "converter_id": "conv-1"}
	}`
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &payload))

	result := remoteBuildResultFromPayload(payload)
	require.JSONEq(t, `{"format":"erofs","converter_id":"conv-1"}`, result.RootfsManifest)
	require.Empty(t, result.ReusedDiffIDs)
}

func TestRemoteBuildResultFromPayloadOlderTCOmitsRootfsFields(t *testing.T) {
	// An older TC's payload has no rootfs_* fields at all: the result must
	// read as ext4 (empty format), not error or panic.
	raw := `{
		"artifact_id": "rfs-payload-legacy",
		"ext4_path": "/tmp/rootfs.ext4",
		"ext4_sha256": "sha256:def",
		"ext4_size_bytes": 1024
	}`
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &payload))

	result := remoteBuildResultFromPayload(payload)
	require.Empty(t, result.RootfsFormat)
	require.Empty(t, result.RootfsManifest)
	require.Empty(t, result.ReusedDiffIDs)
}
