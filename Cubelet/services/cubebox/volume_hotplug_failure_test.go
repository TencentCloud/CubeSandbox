// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shimext "github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestHotplugAttachFailureAdmission(t *testing.T) {
	rejected := status.Error(codes.Unknown, `Others("shim_error_hotplug_conflict: tag already shared")`)
	events := []workflow.VolumeRefEvent{{VolumeID: "data", Referenced: 0}}
	for _, tc := range []struct {
		name                           string
		added, dialFailed              bool
		shimErr                        error
		prepareErr, cleanupErr         error
		events                         []workflow.VolumeRefEvent
		wantCleanup                    int
		wantNotStarted, wantRolledBack bool
	}{
		{name: "lost_reply", added: true, shimErr: io.EOF},
		{name: "timeout", added: true, shimErr: context.DeadlineExceeded},
		{name: "device_failed", added: true, shimErr: status.Error(codes.Unknown, `Others("shim_error_hotplug_device_failed: reply decoding failed")`)},
		{name: "mount_failed", added: true, shimErr: status.Error(codes.Unknown, `Others("shim_error_hotplug_mount_failed: agent reply lost")`)},
		{name: "existing_backend_unknown", shimErr: io.EOF},
		{name: "dial_failed", added: true, dialFailed: true, shimErr: errors.New("dial failed"), wantCleanup: 1, wantRolledBack: true},
		{name: "rejected_new_backend", added: true, shimErr: rejected, events: events, wantCleanup: 1, wantRolledBack: true},
		{name: "rejected_without_ref_event", added: true, shimErr: rejected, wantCleanup: 1, wantRolledBack: true},
		{name: "rejected_existing_backend", shimErr: rejected, wantNotStarted: true},
		{name: "cleanup_failed", added: true, shimErr: rejected, events: events, cleanupErr: errors.New("cleanup failed"), wantCleanup: 1},
		{name: "prepare_not_started", prepareErr: errors.New("prepare rejected"), wantNotStarted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb", cubeboxstore.Status{StartedAt: 1})
			sb.FirstContainer().Config = &cubebox.ContainerConfig{}
			root := installShimArtifactForTest(t, "v0.9.100", map[string]uint32{capability.CapExtHotplugVirtioFS: capability.LevelInitial})
			pinShimArtifactForTest(sb, root, "v0.9.100")
			oldPrepare, oldRelease, oldCall := prepareHotplugPluginVolume, releaseHotplugPluginVolume, callHotplugVirtioFS
			t.Cleanup(func() {
				prepareHotplugPluginVolume, releaseHotplugPluginVolume, callHotplugVirtioFS = oldPrepare, oldRelease, oldCall
			})
			prepareHotplugPluginVolume = func(context.Context, string, string, string, string, string, string, bool) (storage.HotplugPrepare, error) {
				return storage.HotplugPrepare{BindPath: "/test/backend", Added: tc.added, NotStarted: tc.prepareErr != nil}, tc.prepareErr
			}
			cleanupCalls, shimCalls := 0, 0
			releaseHotplugPluginVolume = func(context.Context, string, string) ([]workflow.VolumeRefEvent, error) {
				cleanupCalls++
				return tc.events, tc.cleanupErr
			}
			callHotplugVirtioFS = func(context.Context, string, *shimext.HotplugVirtioFsRequest) (bool, error) {
				shimCalls++
				return tc.dialFailed || shimHotplugNotStarted(tc.shimErr), tc.shimErr
			}
			s := createServiceForTest(sb, &fakeCreateFlow{}, time.Minute)
			rsp, err := s.Update(t.Context(), &cubebox.UpdateCubeSandboxRequest{
				RequestID: "attach", SandboxID: "sb", Annotations: map[string]string{
					constants.MasterAnnotationsUpdateAction: "attach-volume",
					cubebox.AnnotationRuntimeVolumeHotplug:  `{"volumeID":"data","containerPath":"/data","driver":"cos"}`,
				},
			})
			require.NoError(t, err)
			require.NotEqual(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
			require.Equal(t, tc.wantCleanup, cleanupCalls)
			require.Equal(t, tc.wantNotStarted, string(rsp.GetExtInfo()[cubebox.ExtVolumeAttachNotStarted]) == "true")
			require.Equal(t, tc.wantRolledBack, string(rsp.GetExtInfo()[cubebox.ExtVolumeCreateRolledBack]) == "true")
			if tc.wantRolledBack && len(tc.events) > 0 {
				var got []workflow.VolumeRefEvent
				require.NoError(t, json.Unmarshal(rsp.GetExtInfo()[constants.CubeExtVolumeRefEvents], &got))
				require.Equal(t, tc.events, got)
			} else {
				require.NotContains(t, rsp.GetExtInfo(), constants.CubeExtVolumeRefEvents)
			}
			if tc.prepareErr != nil {
				require.Zero(t, shimCalls)
			} else {
				require.Equal(t, 1, shimCalls)
			}
		})
	}
}

func TestShimHotplugNotStarted(t *testing.T) {
	for _, code := range []string{
		capability.ErrCodeHotplugInvalidArgument,
		capability.ErrCodeHotplugNotRunning,
		capability.ErrCodeHotplugFrozen,
		capability.ErrCodeHotplugConflict,
		capability.ErrCodeHotplugUnavailable,
	} {
		t.Run(code, func(t *testing.T) {
			err := status.Error(codes.Unknown, fmt.Sprintf(`Others("%s: rejected")`, code))
			require.True(t, shimHotplugNotStarted(err))
		})
	}

	rejection := `Others("shim_error_hotplug_conflict: tag already shared")`
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"nil", nil},
		{"lost_reply", io.EOF},
		{"timeout", context.DeadlineExceeded},
		{"transport_unavailable", status.Error(codes.Unavailable, rejection)},
		{"rpc_timeout", status.Error(codes.DeadlineExceeded, rejection)},
		{"device_failed", status.Error(codes.Unknown, `Others("shim_error_hotplug_device_failed: add_fs failed")`)},
		{"mount_failed", status.Error(codes.Unknown, `Others("shim_error_hotplug_mount_failed: agent reply lost")`)},
		{"code_in_detail", status.Error(codes.Unknown, `Others("shim_error_hotplug_mount_failed: volume shim_error_hotplug_conflict failed")`)},
		{"unknown_code", status.Error(codes.Unknown, `Others("shim_error_future: rejected")`)},
		{"missing_wrapper", status.Error(codes.Unknown, "shim_error_hotplug_conflict: rejected")},
		{"nested_wrapper", status.Error(codes.Unknown, `Others("Others(\"shim_error_hotplug_conflict: rejected\")")`)},
		{"prefix", status.Error(codes.Unknown, "failed: "+rejection)},
		{"suffix", status.Error(codes.Unknown, rejection+" extra")},
		{"missing_separator", status.Error(codes.Unknown, `Others("shim_error_hotplug_conflict")`)},
		{"plain_error", errors.New(rejection)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, shimHotplugNotStarted(tc.err))
		})
	}
}

func TestDialHotplugVirtioFSNotStarted(t *testing.T) {
	notStarted, err := dialHotplugVirtioFS(t.Context(), "missing-hotplug-"+rand.Text(), &shimext.HotplugVirtioFsRequest{})
	require.Error(t, err)
	require.True(t, notStarted)
}
