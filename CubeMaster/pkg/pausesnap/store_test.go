// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package pausesnap

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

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
	require.ErrorIs(t, Complete(ctx, "s", "snap", "source", "127.0.0.1", "cubebox", nil, ""), ErrNotFound)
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
}

func TestIdleExpiryBindingCASAndPagination(t *testing.T) {
	db := setupPauseDeleteTest(t)
	ctx := context.Background()
	due := int64(100)
	for i := 0; i <= duePageSize; i++ {
		id := fmt.Sprintf("%02d", i)
		seedPauseBinding(t, db, id, "snap-"+id, StatusReady, "127.0.0.1")
		require.NoError(t, SetIdleExpiry(ctx, id, "snap-"+id, "p1", &due))
	}
	seedPauseBinding(t, db, "nobase", "snap-nobase", StatusReady, "127.0.0.1")
	seedPauseBinding(t, db, "creating", "snap-creating", StatusCreating, "127.0.0.1")
	require.ErrorIs(t, SetIdleExpiry(ctx, "creating", "snap-creating", "p1", &due), ErrNotFound)
	before, err := listDue(ctx, due-1, nil)
	require.NoError(t, err)
	require.Empty(t, before)
	page, err := listDue(ctx, due, nil)
	require.NoError(t, err)
	require.Len(t, page, duePageSize)
	last, err := listDue(ctx, due, &page[len(page)-1])
	require.NoError(t, err)
	require.Len(t, last, 1)
	require.Equal(t, "snap-16", last[0].SnapshotID)

	stale := page[0]
	require.NoError(t, SetIdleExpiry(ctx, stale.SandboxID, stale.SnapshotID, "p2", nil))
	r, err := GetBySandbox(ctx, stale.SandboxID)
	require.NoError(t, err)
	require.False(t, stale.Matches(r, due))
	require.ErrorIs(t, DeleteDueBinding(ctx, stale), ErrNotFound)
	require.NoError(t, Delete(ctx, stale.SnapshotID))
	seedPauseBinding(t, db, stale.SandboxID, "snap-replacement", StatusReady, "127.0.0.1")
	require.NoError(t, SetIdleExpiry(ctx, stale.SandboxID, "snap-replacement", "p1", &due))
	require.ErrorIs(t, DeleteDueBinding(ctx, stale), ErrNotFound)
	r, err = GetBySandbox(ctx, stale.SandboxID)
	require.NoError(t, err)
	require.Equal(t, "snap-replacement", r.SnapshotID)
	d := last[0]
	require.True(t, d.Matches(mustGetDueRecord(t, ctx, d), due))
	require.ErrorIs(t, DeleteDueBinding(ctx, d), ErrNotFound, "an unconfirmed row cannot be finalized")
	require.NoError(t, ConfirmDueBinding(ctx, d))
	require.True(t, mustGetDueRecord(t, ctx, d).ExpiryCleanupConfirmed())
	require.ErrorIs(t, SetIdleExpiry(ctx, d.SandboxID, d.SnapshotID, "new", &due), ErrNotFound)
	pending, err := listDue(ctx, due, &page[len(page)-1])
	require.NoError(t, err)
	require.Contains(t, pending, d, "Master cleanup failures remain discoverable after restart")
	require.Error(t, RemoveDueOnNode(ctx, d, mustGetDueRecord(t, ctx, d), "127.0.0.1"), "a confirmed row cannot cause another node RPC")
	require.NoError(t, DeleteDueBinding(ctx, d))
}

func mustGetDueRecord(t *testing.T, ctx context.Context, d DueBinding) *Record {
	t.Helper()
	r, err := GetBySandbox(ctx, d.SandboxID)
	require.NoError(t, err)
	return r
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
