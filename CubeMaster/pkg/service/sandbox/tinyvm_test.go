// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestIsTinyVMSandboxReadsThePersistedSpec(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "tinyvm.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxspec.Init(db))
	t.Cleanup(func() { _ = sandboxspec.Init(nil) })

	ctx := context.Background()
	require.NoError(t, sandboxspec.Put(ctx, "sb-tinyvm",
		&types.CreateCubeSandboxReq{InstanceType: "cubebox", RuntimeHandler: "tinyvm"}, sandboxspec.PutOptions{}))
	require.NoError(t, sandboxspec.Put(ctx, "sb-cube",
		&types.CreateCubeSandboxReq{InstanceType: "cubebox"}, sandboxspec.PutOptions{}))

	require.True(t, IsTinyVMSandbox(ctx, "sb-tinyvm"))
	require.False(t, IsTinyVMSandbox(ctx, "sb-cube"))
	require.False(t, IsTinyVMSandbox(ctx, "never-created"), "a missing spec is not a tinyvm sandbox")
}
