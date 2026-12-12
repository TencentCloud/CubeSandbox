// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestMain(m *testing.M) {
	// Unit tests have no Redis. Production still takes the sandbox lifecycle lock.
	holdSandboxLifecycleLock = func(ctx context.Context, _, _ string, fn func(context.Context) error) error {
		return fn(ctx)
	}
	// Unit tests start with the pause-pin backfill done, so last-owner cleanup
	// and redo behave as after startup. Gate tests reset it themselves.
	pauseRootfsBackfillDone.Store(true)
	os.Exit(m.Run())
}

func TestRejectRollbackMountDrift(t *testing.T) {
	orig := loadSandboxCreateRequestFn
	t.Cleanup(func() { loadSandboxCreateRequestFn = orig })
	current := &sandboxtypes.CreateCubeSandboxReq{Annotations: map[string]string{
		"plugin-volume-mounts": `[{"name":"data","container_path":"/data/vol"}]`,
	}}
	loadSandboxCreateRequestFn = func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return current, nil
	}
	stored, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rejectRollbackMountDrift(context.Background(), "sb", &models.SnapshotRecord{RequestJSON: string(stored)}); err == nil {
		t.Fatal("rollback must be rejected when the live spec has a mount the snapshot does not")
	}
	stored, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := rejectRollbackMountDrift(context.Background(), "sb", &models.SnapshotRecord{RequestJSON: string(stored)}); err != nil {
		t.Fatal(err)
	}
}
