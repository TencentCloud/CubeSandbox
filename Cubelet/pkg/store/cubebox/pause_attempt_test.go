// Copyright (c) 2027 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestPauseAttemptBeginCommitClear(t *testing.T) {
	cb := &CubeBox{}
	require.Nil(t, cb.PauseAttemptCopy())

	// Nothing in flight: commit and clear change nothing.
	cb.CommitPauseAttempt()
	cb.ClearPauseAttempt()
	require.Nil(t, cb.PauseAttemptCopy())

	cb.BeginPauseAttempt("snap-new", "snap-old", "xfs")
	require.Equal(t, &PauseAttempt{SnapshotID: "snap-new", PrevSnapshotID: "snap-old", Backend: "xfs"}, cb.PauseAttemptCopy())

	cb.CommitPauseAttempt()
	require.True(t, cb.PauseAttemptCopy().Committed)

	// A new attempt starts uncommitted.
	cb.BeginPauseAttempt("snap-next", "", "xfs")
	require.Equal(t, &PauseAttempt{SnapshotID: "snap-next", Backend: "xfs"}, cb.PauseAttemptCopy())

	cb.ClearPauseAttempt()
	require.Nil(t, cb.PauseAttemptCopy())
}

func TestPauseAttemptCopyIsIndependent(t *testing.T) {
	cb := &CubeBox{}
	cb.BeginPauseAttempt("snap-new", "snap-old", "xfs")

	got := cb.PauseAttemptCopy()
	got.Committed = true
	got.SnapshotID = "changed"
	require.Equal(t, &PauseAttempt{SnapshotID: "snap-new", PrevSnapshotID: "snap-old", Backend: "xfs"}, cb.PauseAttemptCopy())

	copied := cb.DeepCopy()
	cb.CommitPauseAttempt()
	require.False(t, copied.PauseAttemptCopy().Committed)
}

func TestPauseAttemptNilReceivers(t *testing.T) {
	var cb *CubeBox
	cb.BeginPauseAttempt("snap-new", "", "xfs")
	cb.CommitPauseAttempt()
	cb.ClearPauseAttempt()
	require.Nil(t, cb.PauseAttemptCopy())
	require.Nil(t, (*PauseAttempt)(nil).DeepCopy())
}

// After a restart the shim may report a guest as paused although its Pause
// never finished. Such a sandbox is PAUSING until the attempt is settled.
func TestReconcileRecoveredPauseAttempt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		attempt   bool
		committed bool
		status    Status
		want      cubebox.ContainerState
	}{
		{name: "pause cut off, shim reports paused", attempt: true, status: Status{PausedAt: 7}, want: cubebox.ContainerState_CONTAINER_PAUSING},
		{name: "pause cut off, guest runs", attempt: true, status: Status{StartedAt: 7}, want: cubebox.ContainerState_CONTAINER_RUNNING},
		{name: "pause committed", attempt: true, committed: true, status: Status{PausedAt: 7}, want: cubebox.ContainerState_CONTAINER_PAUSED},
		{name: "no pause in flight", status: Status{PausedAt: 7}, want: cubebox.ContainerState_CONTAINER_PAUSED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cb := createTestCubeBox("box1", "")
			for _, c := range cb.AllContainers() {
				c.Status = StoreStatus(tc.status)
			}
			if tc.attempt {
				cb.BeginPauseAttempt("snap-new", "", "xfs")
			}
			if tc.committed {
				cb.CommitPauseAttempt()
			}

			cb.ReconcileRecoveredPauseAttempt()
			require.NotEmpty(t, cb.AllContainers())
			for _, c := range cb.AllContainers() {
				st := c.Status.Get()
				require.Equal(t, tc.want, st.State())
				if tc.want == cubebox.ContainerState_CONTAINER_PAUSING {
					require.Equal(t, int64(7), st.PausingAt, "the time the shim reported is kept")
					require.Zero(t, st.PausedAt)
				}
			}
		})
	}
}

func TestPauseAttemptSurvivesStoreSync(t *testing.T) {
	store, cleanup := createTestStore(t)
	defer cleanup()

	box := createTestCubeBox("box1", "")
	store.Add(box)
	read := func() *PauseAttempt {
		raw, err := store.db.Get(DBBucketSandbox, "box1")
		require.NoError(t, err)
		var restored CubeBox
		require.NoError(t, json.Unmarshal(raw, &restored))
		return restored.PauseAttempt
	}

	require.NoError(t, store.Sync("box1"))
	require.Nil(t, read())

	box.BeginPauseAttempt("snap-new", "snap-old", "xfs")
	require.NoError(t, store.Sync("box1"))
	require.Equal(t, &PauseAttempt{SnapshotID: "snap-new", PrevSnapshotID: "snap-old", Backend: "xfs"}, read())

	box.CommitPauseAttempt()
	require.NoError(t, store.Sync("box1"))
	require.True(t, read().Committed)

	box.ClearPauseAttempt()
	require.NoError(t, store.Sync("box1"))
	require.Nil(t, read())
}
