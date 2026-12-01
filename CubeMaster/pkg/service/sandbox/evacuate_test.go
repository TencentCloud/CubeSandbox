// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestNodeLostReadsDispositionLabel(t *testing.T) {
	cases := []struct {
		label string
		want  bool
	}{
		{"", false},
		{"healthy", false},
		{"down", true},
		{"Down", true},
		{" DOWN ", true},
		{"maintenance", false},
	}
	for _, tc := range cases {
		n := &node.Node{NodeLabels: map[string]string{}}
		if tc.label != "" {
			n.NodeLabels[DispositionLabel] = tc.label
		}
		require.Equalf(t, tc.want, NodeLost(n), "label=%q", tc.label)
	}
	require.False(t, NodeLost(nil))
}

func TestEvacuationEligibility(t *testing.T) {
	require.True(t, restartPolicyKeeps("OnFailure"))
	require.True(t, restartPolicyKeeps("Always"))
	require.False(t, restartPolicyKeeps("Never"))
	require.False(t, restartPolicyKeeps(""))
	require.True(t, crossNodeBackend("jfs"))
	require.True(t, crossNodeBackend("S3"))
	require.False(t, crossNodeBackend("xfs"))
	require.False(t, crossNodeBackend(""))
}

// TestBuildEvacuationRequestStripsBindings locks the replay contract: the
// source node is gone, so its snapshot/pause catalogs must not leak into the
// new create. A template fallback switches to rootfs-only cold boot.
func TestBuildEvacuationRequestStripsBindings(t *testing.T) {
	original := &types.CreateCubeSandboxReq{
		Request:           &types.Request{RequestID: "orig"},
		InstanceType:      "cubebox",
		RestartPolicy:     "OnFailure",
		SnapshotDir:       "/snap/dir",
		SnapshotMode:      "full",
		InsId:             "node-a",
		InsIp:             "10.0.0.1",
		DistributionScope: []string{"node-a"},
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:     "tpl-keep",
			constants.CubeAnnotationRuntimeSnapshotID:         "snap-1",
			constants.CubeAnnotationRuntimeSnapshotAttachedAt: "2026-05-01T00:00:00Z",
			constants.CubeAnnotationSnapshotRemoteUUIDs:       "uuid:1",
			constants.CubeAnnotationSnapshotCrossNode:         "true",
			constants.CubeAnnotationPauseSnapshotID:           "pause-1",
			constants.CubeAnnotationDesiredSandboxID:          "old",
			constants.CubeAnnotationOwnerEpoch:                "3",
			constants.CubeAnnotationJFSTemplateVariantID:      "tpl-keep-hf1-old",
		},
		Labels: map[string]string{"app": "keep"},
	}

	req, err := buildEvacuationRequest(original, "sb", 5, nil)
	require.NoError(t, err)
	require.Equal(t, "5", req.Annotations[constants.CubeAnnotationOwnerEpoch])
	require.NotNil(t, req.Request)
	require.NotEqual(t, "orig", req.Request.RequestID)
	require.Empty(t, req.SnapshotDir)
	require.Empty(t, req.SnapshotMode)
	require.Empty(t, req.InsId)
	require.Empty(t, req.InsIp)
	require.Empty(t, req.DistributionScope, "the original placement scope must not constrain the scheduler")
	require.Equal(t, "OnFailure", req.RestartPolicy)
	require.Equal(t, "keep", req.Labels["app"])

	require.Equal(t, "tpl-keep", req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
	require.Equal(t, "true", req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal])
	for _, k := range []string{
		constants.CubeAnnotationRuntimeSnapshotID,
		constants.CubeAnnotationRuntimeSnapshotAttachedAt,
		constants.CubeAnnotationSnapshotRemoteUUIDs,
		constants.CubeAnnotationSnapshotCrossNode,
		constants.CubeAnnotationPauseSnapshotID,
		constants.CubeAnnotationJFSTemplateVariantID,
	} {
		_, present := req.Annotations[k]
		require.Falsef(t, present, "annotation %q must not be replayed", k)
	}
	require.Equal(t, "sb", req.Annotations[constants.CubeAnnotationDesiredSandboxID])
	require.Equal(t, "5", req.Annotations[constants.CubeAnnotationOwnerEpoch])

	// The caller's request must not be mutated.
	require.Equal(t, "old", original.Annotations[constants.CubeAnnotationDesiredSandboxID])
	require.Equal(t, "3", original.Annotations[constants.CubeAnnotationOwnerEpoch])
}

// TestEvacuationTargetsUsesFullHealthyList is the regression guard for the
// "0 means at most zero nodes" trap: automatic target selection must see every
// healthy node, exclude the source, and exclude nodes already marked down.
func TestEvacuationTargetsUsesFullHealthyList(t *testing.T) {
	orig := healthyNodeList
	t.Cleanup(func() { healthyNodeList = orig })

	healthyNodeList = func() node.NodeList {
		var l node.NodeList
		l.Append(&node.Node{InsID: "source", IP: "10.0.0.1", Healthy: true})
		l.Append(&node.Node{InsID: "target", IP: "10.0.0.2", Healthy: true,
			NodeLabels: map[string]string{}})
		l.Append(&node.Node{InsID: "down", IP: "10.0.0.3", Healthy: true,
			NodeLabels: map[string]string{DispositionLabel: DispositionDown}})
		return l
	}

	targets, err := evacuationTargets("source", nil)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "target", targets[0].ID())
}

// TestClassifyForDispositionUnifiesInventoryAndEvacuation verifies the single
// classification function used by inventory, alerts, recovery cleanup, and
// evacuation: an OnFailure sandbox that never restarted (no status row) must
// still read its policy from the spec rather than being classified no_restart.
func TestClassifyForDispositionUnifiesInventoryAndEvacuation(t *testing.T) {
	spec := sandboxspec.SpecRow{SandboxID: "sb-1", Backend: "jfs"}
	onFailureReq := &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "jfs"}

	// No status row at all: must fall back to spec RestartPolicy.
	cls := ClassifyForDisposition(spec, onFailureReq, nil, false, nil, nil)
	require.Equal(t, "evacuable_template", cls.Group)
	require.True(t, cls.Evacuable)
	require.Equal(t, "OnFailure", cls.RestartPolicy)

	// Host-dir mount is local_only even on jfs.
	hostMountReq := &types.CreateCubeSandboxReq{
		RestartPolicy: "OnFailure",
		Backend:       "jfs",
		Annotations:   map[string]string{AnnotationHostDirMount: "/host:/mnt"},
	}
	cls = ClassifyForDisposition(spec, hostMountReq, nil, false, nil, nil)
	require.Equal(t, "local_only", cls.Group)
	require.Equal(t, "host_mount", cls.SkipReason)
	require.False(t, cls.Evacuable)

	// Terminal restart state is gave_up.
	cls = ClassifyForDisposition(spec, onFailureReq, &models.SandboxStatus{RestartPolicy: "OnFailure", RestartState: "GaveUp"}, false, nil, nil)
	require.Equal(t, "gave_up", cls.Group)
	require.False(t, cls.Evacuable)

	// Paused takes precedence over backend/snapshots.
	cls = ClassifyForDisposition(spec, onFailureReq, nil, true, nil, nil)
	require.Equal(t, "paused", cls.Group)
	require.False(t, cls.Evacuable)

	// Never policy is no_restart.
	cls = ClassifyForDisposition(spec, &types.CreateCubeSandboxReq{RestartPolicy: "Never", Backend: "jfs"}, nil, false, nil, nil)
	require.Equal(t, "no_restart", cls.Group)
	require.False(t, cls.Evacuable)

	// Ready snapshot upgrades to evacuable_snapshot.
	snap := candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "jfs")
	cls = ClassifyForDisposition(spec, onFailureReq, nil, false, []snapshotsource.Snapshot{snap}, nil)
	require.Equal(t, "evacuable_snapshot", cls.Group)
	require.True(t, cls.Evacuable)
	require.Equal(t, snap.SnapshotID, cls.SnapshotID)
}

// TestApplyOutcomeKeepsSkipped locks the already_moved pass-through: a target
// that skipped the sandbox must not surface as a success.
func TestApplyOutcomeKeepsSkipped(t *testing.T) {
	item := EvacuateItem{SandboxID: "sb", Group: "evacuable_template"}
	applyOutcome(&item, &EvacuateItem{
		SandboxID: "sb", State: EvacuateSkipped, Reason: "already_moved",
	})
	require.Equal(t, EvacuateSkipped, item.State)
	require.Equal(t, "already_moved", item.Reason)
	require.Empty(t, item.TargetNodeID)

	applyOutcome(&item, &EvacuateItem{
		SandboxID: "sb", State: EvacuateSucceeded,
		TargetNodeID: "node-b", TargetNodeIP: "10.0.0.2", OwnerEpoch: 3,
	})
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, "node-b", item.TargetNodeID)
	require.Equal(t, int64(3), item.OwnerEpoch)
}
