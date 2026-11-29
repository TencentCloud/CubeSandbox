// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

// newTinyVMTemplateTestDB mirrors the production schema our upsert relies on:
// the baseline migration declares template_id UNIQUE, which AutoMigrate on
// sqlite does not reproduce.
func newTinyVMTemplateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newMigrateSharedStoreTestDB(t)
	require.NoError(t, db.Exec(
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_template_id ON t_cube_template_definition (template_id)").Error)
	return db
}

func TestRegisterTinyVMTemplateStoresAReadyMetadataTemplate(t *testing.T) {
	db := newTinyVMTemplateTestDB(t)
	ctx := context.Background()

	info, err := RegisterTinyVMTemplate(ctx, TinyVMTemplateSpec{
		TemplateID:       "tpl-tinyvm",
		SandswapTemplate: "p0:v1",
		DisplayName:      "tinyvm-p0",
		CPU:              "250m",
		MemoryMB:         128,
	})
	require.NoError(t, err)
	require.Equal(t, "tpl-tinyvm", info.TemplateID)
	require.Equal(t, StatusReady, info.Status)
	require.Equal(t, "tinyvm-p0", info.DisplayName)
	require.Equal(t, constants.RuntimeHandlerTinyVM, info.RuntimeHandler)

	var row models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-tinyvm").First(&row).Error)
	require.Equal(t, TemplateKindTemplate, row.Kind)
	require.Equal(t, StatusReady, row.Status)

	var stored sandboxtypes.CreateCubeSandboxReq
	require.NoError(t, json.Unmarshal([]byte(row.RequestJSON), &stored))
	require.Equal(t, constants.RuntimeHandlerTinyVM, stored.RuntimeHandler)
	require.Equal(t, "p0:v1", stored.Annotations[constants.AnnotationTinyVMSandswapTemplate])
	require.Equal(t, "tpl-tinyvm", stored.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	require.Len(t, stored.Containers, 1)
	require.Equal(t, "250m", stored.Containers[0].Resources.Cpu)
	require.Equal(t, "128Mi", stored.Containers[0].Resources.Mem)
}

func TestRegisterTinyVMTemplateIsIdempotent(t *testing.T) {
	db := newTinyVMTemplateTestDB(t)
	ctx := context.Background()
	spec := TinyVMTemplateSpec{TemplateID: "tpl-tinyvm", SandswapTemplate: "p0:v1"}
	_, err := RegisterTinyVMTemplate(ctx, spec)
	require.NoError(t, err)

	spec.MemoryMB = 512
	spec.DisplayName = "renamed"
	info, err := RegisterTinyVMTemplate(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, "renamed", info.DisplayName)

	var count int64
	require.NoError(t, db.Model(&models.TemplateDefinition{}).
		Where("template_id = ?", "tpl-tinyvm").Count(&count).Error)
	require.EqualValues(t, 1, count, "re-registration must update the row, not add one")
}

func TestRegisterTinyVMTemplateRejectsMalformedInput(t *testing.T) {
	newMigrateSharedStoreTestDB(t)
	ctx := context.Background()
	cases := []TinyVMTemplateSpec{
		{SandswapTemplate: "p0:v1"},
		{TemplateID: "tpl-tinyvm"},
		{TemplateID: "tpl-tinyvm", SandswapTemplate: "p0"},
		{TemplateID: "tpl-tinyvm", SandswapTemplate: "p0:v1", CPU: "not-a-quantity"},
	}
	for _, spec := range cases {
		_, err := RegisterTinyVMTemplate(ctx, spec)
		require.ErrorIs(t, err, ErrTinyVMTemplateInvalid, "spec %+v", spec)
	}
}

func TestIsTinyVMRequest(t *testing.T) {
	require.True(t, isTinyVMRequest(&sandboxtypes.CreateCubeSandboxReq{RuntimeHandler: " tinyvm "}))
	require.False(t, isTinyVMRequest(&sandboxtypes.CreateCubeSandboxReq{RuntimeHandler: "cube"}))
	require.False(t, isTinyVMRequest(nil))
}

func TestRejectTinyVMSnapshot(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "spec.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxspec.Init(db))
	t.Cleanup(func() { _ = sandboxspec.Init(nil) })
	ctx := context.Background()
	require.NoError(t, sandboxspec.Put(ctx, "sb-cube",
		&sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"}, sandboxspec.PutOptions{}))
	require.NoError(t, sandboxspec.Put(ctx, "sb-tinyvm",
		&sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox", RuntimeHandler: "tinyvm"}, sandboxspec.PutOptions{}))

	require.NoError(t, rejectTinyVMSnapshot(ctx, "sb-cube", "snapshots"))
	err = rejectTinyVMSnapshot(ctx, "sb-tinyvm", "snapshots")
	require.Error(t, err)
	require.Contains(t, err.Error(), snapshotmode.ErrTinyVMSnapshotUnsupported)
	require.Equal(t, snapshotmode.KindClientError, snapshotmode.Classify(err.Error()),
		"the refusal must map to a 400, not a 500")
}
