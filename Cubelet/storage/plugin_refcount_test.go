// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
)

// emptyCubeboxAPI mimics the cubebox store during storage init, before
// RecoverAllCubebox has loaded any sandbox.
type emptyCubeboxAPI struct{ cubes.CubeboxAPI }

func (emptyCubeboxAPI) List() []*cubeboxstore.CubeBox { return []*cubeboxstore.CubeBox{} }

func TestCollectLiveSandboxIDsUsesPersistedStorageInfo(t *testing.T) {
	root := t.TempDir()
	db, err := utils.NewCubeStoreExt(filepath.Join(root, "db"), "meta.db", 10, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Set(bucketName, stubKeyName, []byte{}))
	require.NoError(t, db.Set(bucketName, "sb-a", []byte(`{}`)))
	require.NoError(t, db.Set(bucketName, "sb-b", []byte(`{}`)))

	prev := localStorage
	localStorage = &local{config: &Config{RootPath: root}, db: db, cubeboxAPI: emptyCubeboxAPI{}}
	t.Cleanup(func() { localStorage = prev })

	live, err := collectLiveSandboxIDs()
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"sb-a": {}, "sb-b": {}}, live)
}
