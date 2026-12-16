// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestHotplugFailureKeepsDeleteProtectionUntilConfirmed(t *testing.T) {
	probeIncomplete := &cubebox.UpdateCubeSandboxResponse{
		RequestID: "attach",
		Ret: &errorcode.Ret{
			RetCode: errorcode.ErrorCode_UpdateLocalMetaDataFailed,
			RetMsg:  "volume data has storage info without sandbox binding",
		},
	}
	for _, tc := range []struct {
		name, marker string
		rpcErr       error
		probeRsp     *cubebox.UpdateCubeSandboxResponse
		probeErr     error
		wantProbes   int
		reservations int64
	}{
		{name: "unknown outcome", probeRsp: probeIncomplete, wantProbes: 1, reservations: 1},
		{name: "lost response", rpcErr: context.DeadlineExceeded, probeErr: context.DeadlineExceeded, wantProbes: 1, reservations: 1},
		{name: "not started", marker: cubebox.ExtVolumeAttachNotStarted, reservations: 0},
		{name: "rolled back", marker: cubebox.ExtVolumeCreateRolledBack, reservations: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := newEvacuationSpecStore(t)
			require.NoError(t, db.AutoMigrate(&models.VolumeRecord{}))
			row := models.VolumeRecord{VolumeID: "data", Name: "data", Driver: "cos"}
			require.NoError(t, db.Create(&row).Error)
			require.NoError(t, sandboxspec.Put(ctx, "sb", &types.CreateCubeSandboxReq{
				InstanceType: "cubebox", Containers: []*types.Container{{Name: "sandbox"}},
			}, sandboxspec.PutOptions{HostID: "node-a"}))
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(dao.Default, func() *gorm.DB { return db })
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
			attachCalls, probeCalls := 0, 0
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				switch action := req.GetAnnotations()[constants.CubeAnnotationsUpdateAction]; action {
				case updateActionAttachVolume:
					attachCalls++
					_, err := admission.BeginDelete(ctx, db, row.ID)
					require.ErrorIs(t, err, admission.ErrBusy, "attach reserves the volume before dispatch")
					if tc.rpcErr != nil {
						return nil, tc.rpcErr
					}
					rsp := &cubebox.UpdateCubeSandboxResponse{
						RequestID: req.GetRequestID(),
						Ret:       &errorcode.Ret{RetCode: errorcode.ErrorCode_GrpcError, RetMsg: "EOF"},
					}
					if tc.marker != "" {
						rsp.ExtInfo = map[string][]byte{tc.marker: []byte("true")}
					}
					return rsp, nil
				case updateActionAttachVolumeStatus:
					probeCalls++
					_, err := admission.BeginDelete(ctx, db, row.ID)
					require.ErrorIs(t, err, admission.ErrBusy, "reservation remains active while probing status")
					if tc.probeErr != nil {
						return nil, tc.probeErr
					}
					return tc.probeRsp, nil
				default:
					t.Fatalf("unexpected update action %q", action)
					return nil, nil
				}
			})
			result := attachVolumeOnNode(ctx, &types.AttachVolumeRequest{
				RequestID: "attach", SandboxID: "sb", VolumeID: "data", ContainerPath: "/data",
			}, "node-a", "127.0.0.1")
			require.NotZero(t, result.RetCode)
			require.Equal(t, 1, attachCalls)
			require.Equal(t, tc.wantProbes, probeCalls)
			var got models.VolumeRecord
			require.NoError(t, db.First(&got, row.ID).Error)
			require.Zero(t, got.RefCount)
			require.Equal(t, tc.reservations, got.InFlightCreates)
			_, err := admission.BeginDelete(ctx, db, row.ID)
			if tc.reservations != 0 {
				require.ErrorIs(t, err, admission.ErrBusy)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
