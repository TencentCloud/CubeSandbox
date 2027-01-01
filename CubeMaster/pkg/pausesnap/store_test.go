// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package pausesnap

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

func TestBeginFreezesOriginMachineType(t *testing.T) {
	setupPauseDeleteTest(t)
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{
		InsID:      "node-mt",
		IP:         "10.0.0.1",
		NodeLabels: map[string]string{constants.LabelMachineType: "intel-k66"},
	})
	localcache.SetNodeForTest(&node.Node{InsID: "node-blank", IP: "10.0.0.2"})

	ctx := context.Background()
	snapID, err := Begin(ctx, "sb-mt", "node-mt", "10.0.0.1", "cubebox", "cubestor")
	require.NoError(t, err)
	bySandbox, err := GetBySandbox(ctx, "sb-mt")
	require.NoError(t, err)
	require.Equal(t, "intel-k66", bySandbox.OriginMachineType)
	bySnap, err := GetBySnapshotID(ctx, snapID)
	require.NoError(t, err)
	require.Equal(t, "intel-k66", bySnap.OriginMachineType)
	list, err := List(ctx, ListOptions{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "intel-k66", list[0].OriginMachineType)
	bySandboxes, err := ListBySandboxes(ctx, []string{"sb-mt"})
	require.NoError(t, err)
	require.Equal(t, "intel-k66", bySandboxes["sb-mt"].OriginMachineType)

	_, err = Begin(ctx, "sb-blank", "node-blank", "10.0.0.2", "cubebox", "cubestor")
	require.NoError(t, err)
	blank, err := GetBySandbox(ctx, "sb-blank")
	require.NoError(t, err)
	require.Empty(t, blank.OriginMachineType)

	_, err = Begin(ctx, "sb-absent", "node-absent", "10.0.0.3", "cubebox", "cubestor")
	require.NoError(t, err)
	absent, err := GetBySandbox(ctx, "sb-absent")
	require.NoError(t, err)
	require.Empty(t, absent.OriginMachineType)
}

func TestPluginVolumeIDsFromJSON(t *testing.T) {
	t.Parallel()

	require.Nil(t, pluginVolumeIDsFromJSON(""))
	require.Nil(t, pluginVolumeIDsFromJSON("   "))
	require.Nil(t, pluginVolumeIDsFromJSON("{not-json"))
	require.Nil(t, pluginVolumeIDsFromJSON(`[]`))

	raw, err := json.Marshal([]string{" vol-a ", "", "vol-a", "vol-b"})
	require.NoError(t, err)
	require.Equal(t, []string{"vol-a", "vol-b"}, pluginVolumeIDsFromJSON(string(raw)))
}

func TestUniqueNonEmpty(t *testing.T) {
	t.Parallel()

	require.Nil(t, uniqueNonEmpty(nil))
	require.Nil(t, uniqueNonEmpty([]string{}))
	require.Empty(t, uniqueNonEmpty([]string{"", "  "}))
	require.Equal(t, []string{"a", "b"}, uniqueNonEmpty([]string{" a ", "a", "", "b"}))
}

func TestVolumeReleaseIgnores(t *testing.T) {
	ignoredIDs, ignoredVols := VolumeReleaseIgnores(map[string]*Record{
		"ready":    {SnapshotID: "snap-1", Status: StatusReady},
		"failed":   {SnapshotID: "snap-2", Status: StatusFailed, PluginVolumeIDs: []string{"vol-a"}},
		"creating": {SnapshotID: "snap-3", Status: StatusCreating},
	})
	require.Equal(t, []string{"ready"}, ignoredIDs)
	require.Equal(t, map[string]map[string]struct{}{"failed": {"vol-a": {}}}, ignoredVols)
}

func TestResumeDispatchCAS(t *testing.T) {
	db := setupPauseDeleteTest(t)
	ctx := t.Context()
	seedPauseBinding(t, db, "s", "snap", StatusReady, "127.0.0.1")
	marker, err := BeginResume(ctx, "s", "snap", "target", "127.0.0.2", "r1")
	require.NoError(t, err)
	require.Contains(t, marker, "target")
	r, err := GetBySandbox(ctx, "s")
	require.NoError(t, err)
	require.Equal(t, StatusResuming, r.Status)
	require.Equal(t, marker, r.LastError)
	_, err = BeginResume(ctx, "s", "snap", "other", "127.0.0.3", "r2")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, Complete(ctx, "s", "snap", "source", "127.0.0.1", "cubebox", nil), ErrNotFound)
	MarkDeleteFailed(ctx, "s", "snap", "late delete failure")
	require.ErrorIs(t, FinishResume(ctx, "s", "snap", "wrong"), ErrNotFound)
	require.Error(t, Delete(ctx, "snap"), "a stale generic cleanup must not erase an active reservation")
	// RevertResume rolls back only on matching marker.
	require.ErrorIs(t, RevertResume(ctx, "s", "snap", "wrong"), ErrNotFound)
	require.NoError(t, RevertResume(ctx, "s", "snap", marker))
	r, err = GetBySandbox(ctx, "s")
	require.NoError(t, err)
	require.Equal(t, StatusReady, r.Status)
	require.Empty(t, r.LastError)
	// Re-reserve and finish cleanly.
	marker, err = BeginResume(ctx, "s", "snap", "target", "127.0.0.2", "r2")
	require.NoError(t, err)
	require.NoError(t, FinishResume(ctx, "s", "snap", marker))
	_, err = GetBySandbox(ctx, "s")
	require.ErrorIs(t, err, ErrNotFound)

	// DeleteForLostNode removes an interrupted RESUMING row while generic Delete still guards it.
	seedPauseBinding(t, db, "s-lost", "snap-lost", StatusReady, "127.0.0.1")
	_, err = BeginResume(ctx, "s-lost", "snap-lost", "target", "127.0.0.2", "r3")
	require.NoError(t, err)
	require.Error(t, Delete(ctx, "snap-lost"))
	require.NoError(t, DeleteForLostNode(ctx, "snap-lost"))
	_, err = GetBySandbox(ctx, "s-lost")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestGenerateSnapshotIDFormat(t *testing.T) {
	t.Parallel()

	id := GenerateSnapshotID()
	require.True(t, len(id) > len(snapshotIDPrefix))
	require.Equal(t, snapshotIDPrefix, id[:len(snapshotIDPrefix)])
}

func TestIsShimGonePauseSnapshot(t *testing.T) {
	t.Parallel()

	require.True(t, isShimGonePauseSnapshot("READY"))
	require.True(t, isShimGonePauseSnapshot(" ready "))
	require.True(t, isShimGonePauseSnapshot(statusDeleteFailed))
	require.False(t, isShimGonePauseSnapshot(statusFailed))
	require.False(t, isShimGonePauseSnapshot(statusCreating))
	require.False(t, isShimGonePauseSnapshot(""))
}

func TestCompleteDoesNotOverwritePluginVolumeIDsWithNull(t *testing.T) {
	db := setupPauseDeleteTest(t)
	ctx := t.Context()

	snapID, err := Begin(ctx, "sb-vol", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)

	// Completing with nil volume IDs must not write JSON "null".
	require.NoError(t, Complete(ctx, "sb-vol", snapID, "node-1", "10.0.0.1", "cubebox", nil))
	var raw string
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("plugin_volume_ids").Where("snapshot_id = ?", snapID).Scan(&raw).Error)
	require.NotEqual(t, "null", raw)
	require.Empty(t, raw)

	// Completing with explicit volume IDs persists them; a subsequent Complete with nil preserves them.
	require.NoError(t, Complete(ctx, "sb-vol", snapID, "node-1", "10.0.0.1", "cubebox", []string{"vol-a", "vol-b"}))
	require.NoError(t, Complete(ctx, "sb-vol", snapID, "node-1", "10.0.0.1", "cubebox", nil))
	rec, err := GetBySandbox(ctx, "sb-vol")
	require.NoError(t, err)
	require.Equal(t, []string{"vol-a", "vol-b"}, rec.PluginVolumeIDs)
}
