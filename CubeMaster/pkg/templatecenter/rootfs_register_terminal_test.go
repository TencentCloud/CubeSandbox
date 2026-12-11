// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// An unavailable blob can never be registered by replaying the same report,
// so both the live callback path and the reconcile path must fail the job
// terminally and abandon its fresh objects, instead of retrying.
func TestPrepareAfterRemoteBuildBlobUnavailableIsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		leaveBuilt bool
	}{
		{name: "live callback", leaveBuilt: true},
		{name: "reconcile", leaveBuilt: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var updates []map[string]any
			patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			abandonCalls := 0
			patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
			var jobUpdates []map[string]any
			patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, values map[string]any) error {
				jobUpdates = append(jobUpdates, values)
				return nil
			})

			result := validRemoteBuildResultForCallbackTest(t)
			registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
				return nil, nil, false, fmt.Errorf("finalize: %w: the blob GC is deleting rootfs blob layer/x", errRootfsBlobUnavailable)
			}
			_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result, registrar, tc.leaveBuilt)
			require.ErrorIs(t, err, ErrRemoteBuildResultRejected)
			require.ErrorIs(t, err, errRootfsBlobUnavailable)
			require.Equal(t, 1, abandonCalls)
			require.Len(t, jobUpdates, 1)
			require.Equal(t, JobStatusFailed, jobUpdates[0]["status"])
			require.Empty(t, updates, "a rejected report must never claim distribution")
		})
	}
}

// The "job not resumable, ignore this stale/duplicate BUILT report" default
// branch hands the report's objects to the blob GC; objects an earlier replay
// registered keep their rows and are left alone. A RUNNING job is past
// registration, so the report is just a duplicate and nothing is abandoned.
func TestPrepareAfterRemoteBuildIgnoredReportAbandonsForTerminalJobOnly(t *testing.T) {
	result := validRemoteBuildResultForCallbackTest(t)

	t.Run("terminal job status abandons", func(t *testing.T) {
		var updates []map[string]any
		patchRemoteBuildPrepareDependencies(t, &updates, JobStatusFailed, JobPhaseReady)
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		abandonCalls := 0
		patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })

		continuation, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result,
			func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
				t.Fatal("registrar must not run for a job the status switch already rejected")
				return nil, nil, false, nil
			}, true)
		require.NoError(t, err)
		require.Nil(t, continuation)
		require.Equal(t, 1, abandonCalls)
	})

	t.Run("running job status does not abandon", func(t *testing.T) {
		var updates []map[string]any
		patchRemoteBuildPrepareDependencies(t, &updates, JobStatusRunning, JobPhaseReady)
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		abandonCalls := 0
		patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })

		continuation, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result,
			func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
				t.Fatal("registrar must not run while the job is already running past BUILT")
				return nil, nil, false, nil
			}, true)
		require.NoError(t, err)
		require.Nil(t, continuation)
		require.Zero(t, abandonCalls, "a running job registered its artifact; its report is a duplicate")
	})
}
