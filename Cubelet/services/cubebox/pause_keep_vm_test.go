// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
)

func TestShimSupportsPauseKeepVM(t *testing.T) {
	withKeepVM := capability.Resolved{
		Source:       capability.SourceArtifact,
		Capabilities: capability.Set{capability.CapUpdatePauseToSnapshotKeepVM: 1},
	}
	withoutKeepVM := capability.Resolved{
		Source:       capability.SourceArtifact,
		Capabilities: capability.Set{capability.CapUpdatePauseToSnapshot: 1},
	}
	require.True(t, shimSupportsPauseKeepVM(withKeepVM))
	require.False(t, shimSupportsPauseKeepVM(withoutKeepVM))
	require.False(t, shimSupportsPauseKeepVM(capability.Resolved{}))
}

func TestIsPauseRolledBackError(t *testing.T) {
	require.True(t, isPauseRolledBackError(errors.New("update sandbox failed:"+capability.ErrCodePauseRolledBack+": boom")))
	require.False(t, isPauseRolledBackError(errors.New("some other error")))
	require.False(t, isPauseRolledBackError(nil))
}

func TestClassifyPauseUpdateFailure(t *testing.T) {
	transport := errors.New("ttrpc: closed")
	for _, tc := range []struct {
		name                            string
		err                             error
		keepVM                          bool
		resumed                         bool
		resumeErr                       error
		wantBusy, wantRolled, wantNotFz bool
		wantResumeCalled                bool
	}{
		{name: "shim rolled back", err: errors.New(capability.ErrCodePauseRolledBack), keepVM: true, wantRolled: true},
		{name: "busy reject", err: errors.New(pauseBusyRejectMessage), keepVM: true, wantBusy: true},
		{name: "resumed paused vm", err: transport, keepVM: true, resumed: true, wantRolled: true, wantResumeCalled: true},
		{name: "failed before freeze", err: transport, keepVM: true, wantNotFz: true, wantResumeCalled: true},
		{name: "resume rpc failed", err: transport, keepVM: true, resumeErr: errors.New("dial"), wantResumeCalled: true},
		{name: "legacy shim", err: transport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			busy, rolled, notFrozen := classifyPauseUpdateFailure(tc.err, tc.keepVM, func() (bool, error) {
				called = true
				return tc.resumed, tc.resumeErr
			})
			require.Equal(t, tc.wantBusy, busy)
			require.Equal(t, tc.wantRolled, rolled)
			require.Equal(t, tc.wantNotFz, notFrozen)
			require.Equal(t, tc.wantResumeCalled, called)
		})
	}
}
