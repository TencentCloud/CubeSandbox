// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// An erofs build must fail fast, before any job row is created, when no
// node in scope can run the format -- it must not silently fall back to
// ext4 (the operator turned the format on explicitly) and must not burn a
// build attempt first. ext4 submissions are unaffected by node capability.
func TestTemplateImageSubmit_FailFastRootfsFormatNodes(t *testing.T) {
	tests := []struct {
		name          string
		envFormat     string
		healthyNodes  []*node.Node
		wantErr       error
		expectJobInDB bool
	}{
		{
			name:         "erofs with only incapable nodes fails before any job row",
			envFormat:    RootfsFormatEROFS,
			healthyNodes: []*node.Node{incapableNode("node-incap", "10.0.0.2")},
			wantErr:      ErrNoRootfsFormatNodes,
		},
		{
			name:          "erofs with at least one capable node succeeds",
			envFormat:     RootfsFormatEROFS,
			healthyNodes:  []*node.Node{capableNode("node-cap", "10.0.0.1"), incapableNode("node-incap", "10.0.0.2")},
			expectJobInDB: true,
		},
		{
			name:          "ext4 (format switch unset) is unaffected by node capability",
			envFormat:     "",
			healthyNodes:  []*node.Node{incapableNode("node-incap", "10.0.0.2")},
			expectJobInDB: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvRootfsFormat, tt.envFormat)

			dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
			db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			require.NoError(t, db.AutoMigrate(&models.TemplateDefinition{}, &models.TemplateImageJob{}))
			oldDB := store.db
			store.db = db
			t.Cleanup(func() { store.db = oldDB })

			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(healthyTemplateNodes, func(string) []*node.Node { return tt.healthyNodes })
			origObjectStoreConfigured := artifactObjectStoreConfigured
			artifactObjectStoreConfigured = func() bool { return true }
			t.Cleanup(func() { artifactObjectStoreConfigured = origObjectStoreConfigured })

			req := &types.CreateTemplateFromImageReq{
				Request:           &types.Request{RequestID: "req-" + strings.ReplaceAll(t.Name(), "/", "-")},
				SourceImageRef:    "docker.io/library/nginx:latest",
				WritableLayerSize: "20Gi",
			}

			job, normalizedReq, submitErr := SubmitTemplateFromImageWithoutBuild(context.Background(), req, "http://127.0.0.1:8089")
			if tt.wantErr != nil {
				require.Error(t, submitErr)
				require.True(t, errors.Is(submitErr, tt.wantErr), "expected error %v, got %v", tt.wantErr, submitErr)
				assert.Nil(t, job)
				assert.Nil(t, normalizedReq)
			} else {
				require.NoError(t, submitErr)
				require.NotNil(t, job)
				require.NotNil(t, normalizedReq)
			}

			var jobCount int64
			require.NoError(t, db.Model(&models.TemplateImageJob{}).Count(&jobCount).Error)
			if tt.expectJobInDB {
				assert.Equal(t, int64(1), jobCount, "expected job record in DB")
			} else {
				assert.Equal(t, int64(0), jobCount, "expected no orphan job in DB")
			}
		})
	}
}
