// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cubebox

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestGetLocalSnapshotStorageOptIn(t *testing.T) {
	id := "storage-rpc-test"
	home := t.TempDir()
	seedCatalogForTest(t, &storage.SnapshotCatalogEntry{SnapshotID: id, SnapshotPath: home, MetaDir: filepath.Join(home, "metadata"), RootfsSizeBytes: 1 << 30})
	s := &service{}
	for _, include := range []bool{false, true} {
		rsp, err := s.GetLocalSnapshot(context.Background(), &cubebox.GetLocalSnapshotRequest{SnapshotID: id, IncludeStorage: include})
		require.NoError(t, err)
		require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
		require.EqualValues(t, 1<<30, rsp.Snapshot.RootfsSizeBytes)
		if include {
			require.NotNil(t, rsp.Storage)
			require.Nil(t, rsp.Storage.RootfsAllocatedSizeBytes)
			require.NotEmpty(t, rsp.Storage.Warnings)
		} else {
			require.Nil(t, rsp.Storage)
		}
	}
	rsp, err := s.GetLocalSnapshot(context.Background(), &cubebox.GetLocalSnapshotRequest{SnapshotID: "missing-storage-rpc", IncludeStorage: true})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Nil(t, rsp.Storage)
}
