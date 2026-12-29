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
