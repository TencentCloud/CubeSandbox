// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestManagementCreateRefusal(t *testing.T) {
	local := status.Error(codes.Unauthenticated, "credentials rejected")
	remote := status.Error(codes.Unauthenticated, "credentials rejected")
	for _, tc := range []struct {
		name        string
		reject      error
		noVolume    bool
		newMarker   bool
		settleFails bool
		wantPending int64
		wantStatus  string
	}{
		{name: "create local", reject: local},
		{name: "create remote", reject: remote, wantPending: 1},
		{name: "create settlement failed", reject: local, settleFails: true, wantPending: 1},
		{name: "resume local", reject: local, wantStatus: pausesnap.StatusReady},
		{name: "resume local without volume", reject: local, noVolume: true, wantStatus: pausesnap.StatusReady},
		{name: "resume remote", reject: remote, wantPending: 1, wantStatus: pausesnap.StatusResuming},
		{name: "resume settlement failed", reject: local, settleFails: true, wantPending: 1, wantStatus: pausesnap.StatusResuming},
		{name: "resume marker replaced", reject: local, newMarker: true, wantStatus: pausesnap.StatusResuming},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			db, id, c := newGuardedCreateFixture(t, patches)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.settleFails {
				require.NoError(t, db.Exec(`CREATE TRIGGER fail_settle BEFORE UPDATE ON t_cube_volume
					WHEN NEW.in_flight_creates < OLD.in_flight_creates
					BEGIN SELECT RAISE(ABORT, 'settlement failed'); END`).Error)
			}
			// A handler can return the same status and text as an admission refusal.
			patches.ApplyFunc(grpcconn.RejectedBeforeHandler, func(err error) bool { return err == local })
			patches.ApplyFuncReturn(cubelet.GetCubeletAddr, "unused")
			patches.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, _ *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
				require.NoError(t, admit())
				if !tc.noVolume {
					_, err := admission.BeginDelete(t.Context(), db, id)
					require.ErrorIs(t, err, admission.ErrBusy)
				}
				if tc.newMarker {
					changed := db.Model(&models.PauseSnapshotRecord{}).
						Where("sandbox_id = ? AND status = ?", "sb", pausesnap.StatusResuming).
						Update("last_error", "next-attempt")
					require.NoError(t, changed.Error)
					require.EqualValues(t, 1, changed.RowsAffected)
				}
				cancel()
				return nil, tc.reject
			})
			var response *types.Ret
			if tc.wantStatus != "" {
				require.NoError(t, db.AutoMigrate(&models.PauseSnapshotRecord{}))
				pausesnap.Init(db)
				t.Cleanup(func() { pausesnap.Init(nil) })
				record := models.PauseSnapshotRecord{
					SandboxID: "sb", SnapshotID: "snap", Status: pausesnap.StatusReady, NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs",
				}
				if !tc.noVolume {
					record.PluginVolumeIDs = `["shared"]`
				}
				require.NoError(t, db.Create(&record).Error)
				patches.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
				rsp := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{SandboxID: "sb", RequestID: "r", Action: "resume", InstanceType: "cubebox"}, "127.0.0.1")
				response = rsp.Ret
				rec, err := pausesnap.GetBySandbox(t.Context(), "sb")
				require.NoError(t, err)
				require.Equal(t, tc.wantStatus, rec.Status)
				if tc.newMarker {
					require.Equal(t, "next-attempt", rec.LastError)
				}
			} else {
				c.ctx = ctx
				require.False(t, c.callCubelet())
				response = c.masterRsp.Ret
			}
			if tc.settleFails {
				require.Equal(t, int(errorcode.ErrorCode_DBError), response.RetCode)
				require.Equal(t, "could not settle plugin volume reservation", response.RetMsg)
			} else {
				require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), response.RetCode, response.RetMsg)
				if tc.wantStatus == "" {
					if tc.wantPending == 0 {
						require.Contains(t, response.RetMsg, "not dispatched")
					} else {
						require.Contains(t, response.RetMsg, "outcome unknown")
					}
				}
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			var row models.VolumeRecord
			require.NoError(t, db.First(&row, id).Error)
			require.Equal(t, tc.wantPending, row.InFlightCreates)
			_, err := admission.BeginDelete(t.Context(), db, id)
			if tc.wantPending == 0 {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, admission.ErrBusy)
			}
		})
	}
}
