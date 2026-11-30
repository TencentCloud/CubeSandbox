// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
)

// TestOwnershipGateApply locks the verdict → action mapping: a revoked dead
// sandbox is reclaimed, an owned dead sandbox restarts, and a live sandbox is
// never restarted (its probe is already armed).
func TestOwnershipGateApply(t *testing.T) {
	var restarted, reclaimed []string
	g := &ownershipGate{
		restart: func(c ownershipCandidate) { restarted = append(restarted, c.sandboxID) },
		reclaim: func(_ context.Context, sandboxID string, _ int64, _ string) ([]workflow.VolumeRefEvent, error) {
			reclaimed = append(reclaimed, sandboxID)
			return nil, nil
		},
	}
	cands := []ownershipCandidate{
		{sandboxID: "dead-owned", dead: true},
		{sandboxID: "dead-revoked", dead: true, epoch: 3},
		{sandboxID: "dead-unknown", dead: true},
		{sandboxID: "live-owned"},
	}
	verdicts := map[string]statusclient.OwnershipVerdict{
		"dead-owned":   {SandboxID: "dead-owned", Verdict: statusclient.VerdictOwned},
		"dead-revoked": {SandboxID: "dead-revoked", Verdict: statusclient.VerdictRevoked, Reason: "moved"},
		"live-owned":   {SandboxID: "live-owned", Verdict: statusclient.VerdictOwned},
	}

	g.apply(cands, verdicts)

	require.ElementsMatch(t, []string{"dead-owned", "dead-unknown"}, restarted)
	require.Equal(t, []string{"dead-revoked"}, reclaimed)
}

// TestOwnershipGateDoesNotRestartPausedOrNever is covered by the candidate
// construction in Recover: a candidate with no request is reclaim-only.
func TestOwnershipGateReclaimOnlyCandidate(t *testing.T) {
	restarted := false
	g := &ownershipGate{
		restart: func(ownershipCandidate) { restarted = true },
	}
	g.apply([]ownershipCandidate{{sandboxID: "paused-owned"}}, map[string]statusclient.OwnershipVerdict{
		"paused-owned": {SandboxID: "paused-owned", Verdict: statusclient.VerdictOwned},
	})
	require.False(t, restarted)
}
