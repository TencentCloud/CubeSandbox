// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func recordPauseRouteStrips(t *testing.T, stripped bool, stripErr error) *[]string {
	t.Helper()
	old := stripSandboxProxyDialFieldsFn
	t.Cleanup(func() { stripSandboxProxyDialFieldsFn = old })
	var calls []string
	stripSandboxProxyDialFieldsFn = func(_ context.Context, sandboxID, nodeIP string) (bool, error) {
		calls = append(calls, sandboxID+"@"+nodeIP)
		return stripped, stripErr
	}
	return &calls
}

func TestPauseReleasesRouteOnlyAfterSuccess(t *testing.T) {
	for _, failure := range []string{"", "node", "timeout", "complete"} {
		t.Run("failure="+failure, func(t *testing.T) {
			lifecycleBuffer(t)
			patchPauseDependencies(t, failure, "xfs")
			calls := recordPauseRouteStrips(t, false, nil)

			rsp := pauseSandbox(context.Background(), &types.UpdateRequest{SandboxID: "sb", InstanceType: "cubebox"}, "", "127.0.0.1")

			if failure == "" {
				require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
				require.Equal(t, []string{"sb@127.0.0.1"}, *calls)
				return
			}
			require.NotEqual(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
			require.Empty(t, *calls, "a failed pause may leave the sandbox running; its route must stay")
		})
	}
}

func TestReleasePausedSandboxRoutePurgesOnlyStrippedRoutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stripped  bool
		stripErr  error
		wantPurge bool
	}{
		{name: "stripped", stripped: true, wantPurge: true},
		{name: "nothing to strip", stripped: false},
		{name: "strip failed", stripErr: errors.New("redis down")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recordPauseRouteStrips(t, tc.stripped, tc.stripErr)
			purged := stubRouteOwner(t, nil, nil, errors.New("purge failures are logged only"))

			releasePausedSandboxRoute(context.Background(), "sb", "10.0.0.1")

			if tc.wantPurge {
				require.Equal(t, []string{"sb@10.0.0.1"}, *purged)
			} else {
				require.Empty(t, *purged)
			}
		})
	}
}
