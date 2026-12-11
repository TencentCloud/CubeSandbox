// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubes

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

func TestLocalSyncWhileCubeBoxWriteLocked(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		op        func(*local, *cubeboxstore.CubeBox) error
		wantEvent bool
		deleted   bool
	}{
		{name: "save", wantEvent: true, op: func(l *local, box *cubeboxstore.CubeBox) error {
			return l.Save(ctx, box)
		}},
		{name: "save without event", op: func(l *local, box *cubeboxstore.CubeBox) error {
			return l.Save(ctx, box, WithNoEvent)
		}},
		{name: "sync", wantEvent: true, op: func(l *local, box *cubeboxstore.CubeBox) error {
			return l.SyncByID(ctx, box.ID)
		}},
		{name: "sync without event", op: func(l *local, box *cubeboxstore.CubeBox) error {
			return l.SyncByID(ctx, box.ID, WithNoEvent)
		}},
		{name: "delete container", deleted: true, op: func(l *local, box *cubeboxstore.CubeBox) error {
			return l.Delete(ctx, &DeleteOption{CubeboxID: box.ID, ContainerID: "child"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := utils.NewCubeStoreExt(t.TempDir(), "meta.db", 1, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			box := testRecoveryCubeBox(time.Now())
			box.SandboxID = box.ID
			box.AddContainer(&cubeboxstore.Container{Metadata: cubeboxstore.Metadata{
				ID: "child", SandboxID: box.ID,
			}})
			l := &local{
				db:           db,
				cubeboxStore: cubeboxstore.NewStore(db),
				client:       newRecoveryClient(t, recoveryMissingStore{}, recoveryTasks{}),
				eventChan:    make(chan *CubeboxEvent, 1),
			}
			l.cubeboxStore.Add(box)
			done := make(chan error, 1)
			go func() {
				box.Lock()
				defer box.Unlock()
				done <- tc.op(l, box)
			}()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("persistence while holding the CubeBox write lock deadlocked")
			}
			require.Equal(t, tc.wantEvent, len(l.eventChan) == 1)
			stored, err := db.Get(cubeboxstore.DBBucketSandbox, box.ID)
			require.NoError(t, err)
			var saved cubeboxstore.CubeBox
			require.NoError(t, json.Unmarshal(stored, &saved))
			require.Equal(t, box.ID, saved.ID)
			_, err = saved.ContainersMap.Get("child")
			if tc.deleted {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
