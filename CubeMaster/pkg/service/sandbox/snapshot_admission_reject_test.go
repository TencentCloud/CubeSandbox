// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	codes "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestSnapshotAdmissionRejectionDispatchAccounting(t *testing.T) {
	ensureSandboxTestConfig(t)
	for _, tc := range []struct {
		name       string
		replaced   bool
		priorRPC   bool
		rpcErr     error
		remoteCode codes.ErrorCode
		wantSafe   bool
		wantCode   int
	}{
		{name: "first admission rejects replaced record", replaced: true, wantSafe: true, wantCode: int(errorcode.ErrorCode_Conflict)},
		{name: "earlier dispatch remains protected after local reject", replaced: true, priorRPC: true, wantCode: int(errorcode.ErrorCode_Conflict)},
		{name: "admitted transport timeout remains protected", rpcErr: context.DeadlineExceeded, wantCode: int(errorcode.ErrorCode_ReqCubeAPIFailed)},
		{name: "admitted remote conflict remains protected", remoteCode: codes.ErrorCode_Conflict, wantCode: int(codes.ErrorCode_Conflict)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			db, frozenID, c := newGuardedCreateFixture(t, patches)
			currentID := frozenID
			if tc.replaced {
				require.NoError(t, db.Delete(&models.VolumeRecord{}, frozenID).Error)
				replacement := models.VolumeRecord{VolumeID: "shared", Name: "shared", Driver: "s3"}
				require.NoError(t, db.Create(&replacement).Error)
				currentID = replacement.ID
				require.NotEqual(t, frozenID, currentID)
			}
			c.cubeletReq.SnapshotMode = snapshotmode.Full.String()
			c.cubeletReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = "snap-source"
			c.cubeletReq.Annotations[cubebox.AnnotationRuntimeVolumeRestoreMounts] = fmt.Sprintf(
				`[{"volume_id":"shared","volume_record_id":%d,"container_path":"/data","readonly":true}]`, frozenID)
			c.cubeletReq.Volumes = []*cubebox.Volume{pluginVolumeWireVolume("shared")}
			if tc.priorRPC {
				require.True(t, c.beginCreateDispatch())
				c.retryTimes = 1 // The normal worker increments this after an earlier attempt.
			}
			rpcCalled := false
			patches.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
				if err := admit(); err != nil {
					return nil, err
				}
				rpcCalled = true
				if tc.rpcErr != nil {
					return nil, tc.rpcErr
				}
				return &cubebox.RunCubeSandboxResponse{RequestID: req.GetRequestID(), Ret: &codes.Ret{RetCode: tc.remoteCode}}, nil
			})
			require.False(t, c.callCubelet())
			require.Equal(t, !tc.replaced, rpcCalled)
			require.Equal(t, tc.wantCode, c.masterRsp.Ret.RetCode)
			// This is the same seal used by CreateSandbox's return defer. Only
			// its true result permits HTTP to release the snapshot create pin.
			c.masterRsp.CreateNotStarted = c.abortUndispatchedCreate()
			require.Equal(t, tc.wantSafe, c.masterRsp.CreateNotStarted)
			require.Equal(t, !tc.wantSafe, c.beginCreateDispatch(), "a safely rejected attempt cannot dispatch later")
			var row models.VolumeRecord
			require.NoError(t, db.First(&row, currentID).Error)
			require.Zero(t, row.RefCount)
			if tc.replaced {
				require.Zero(t, row.InFlightCreates, "identity rejection must roll back the reservation transaction")
			} else {
				require.EqualValues(t, 1, row.InFlightCreates, "uncertain RPC outcomes retain their volume reservation")
			}
		})
	}
}
