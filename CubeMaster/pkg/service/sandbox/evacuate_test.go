// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestNodeIsMarkedDown(t *testing.T) {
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
			n.NodeLabels[constants.NodeDispositionLabel] = tc.label
		}
		require.Equalf(t, tc.want, n.IsMarkedDown(), "label=%q", tc.label)
	}
	require.False(t, (*node.Node)(nil).IsMarkedDown())
}

func TestEvacuationEligibility(t *testing.T) {
	require.True(t, restartPolicyKeeps("OnFailure"))
	require.True(t, restartPolicyKeeps("Always"))
	require.False(t, restartPolicyKeeps("Never"))
	require.False(t, restartPolicyKeeps(""))
	require.True(t, crossNodeBackend("jfs"))
	require.True(t, crossNodeBackend("cubestor"))
	require.True(t, crossNodeBackend("CUBESTOR"))
	require.True(t, crossNodeBackend("S3"))
	require.False(t, crossNodeBackend("xfs"))
	require.False(t, crossNodeBackend(""))
}

func TestHasSchedulablePeer(t *testing.T) {
	orig := healthyNodeList
	t.Cleanup(func() { healthyNodeList = orig })

	healthyNodeList = func() node.NodeList {
		var l node.NodeList
		l.Append(&node.Node{InsID: "source", IP: "10.0.0.1", Healthy: true})
		return l
	}
	require.False(t, hasSchedulablePeer("source"))

	healthyNodeList = func() node.NodeList {
		var l node.NodeList
		l.Append(&node.Node{InsID: "source", IP: "10.0.0.1", Healthy: true})
		l.Append(&node.Node{InsID: "down", IP: "10.0.0.2", Healthy: true,
			NodeLabels: map[string]string{constants.NodeDispositionLabel: constants.NodeDispositionDown}})
		l.Append(&node.Node{InsID: "target", IP: "10.0.0.3", Healthy: true,
			NodeLabels: map[string]string{}})
		return l
	}
	require.True(t, hasSchedulablePeer("source"))
}

// TestBuildEvacuationRequestStripsBindings: a replay must not leak the
// source's bindings or placement.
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
			constants.CubeAnnotationRootfsGeneration:          "3",
			constants.CubeAnnotationJFSTemplateVariantID:      "tpl-keep-hf1-old",
		},
		Labels: map[string]string{"app": "keep"},
	}

	req, err := buildEvacuationRequest(original, "sb", 9, nil)
	require.NoError(t, err)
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
	require.Equal(t, "9", req.Annotations[constants.CubeAnnotationRootfsGeneration])

	// The caller's request must not be mutated.
	require.Equal(t, "old", original.Annotations[constants.CubeAnnotationDesiredSandboxID])
	require.Equal(t, "3", original.Annotations[constants.CubeAnnotationRootfsGeneration])
}

func onePrefetch(req *types.CreateCubeSandboxReq, st *models.SandboxStatus, pause *pausesnap.Record, snaps []snapshotsource.Snapshot) *dispositionPrefetch {
	p := &dispositionPrefetch{
		reqs:        map[string]*types.CreateCubeSandboxReq{},
		statuses:    map[string]*models.SandboxStatus{},
		pauses:      map[string]*pausesnap.Record{},
		snaps:       map[string][]snapshotsource.Snapshot{},
		originSnaps: map[string]*snapshotsource.Snapshot{},
	}
	if req != nil {
		p.reqs["sb"] = req
		if st != nil {
			p.statuses["sb"] = st
		}
		if pause != nil {
			p.pauses["sb"] = pause
		}
		if snaps != nil {
			p.snaps["sb"] = snaps
		}
	}
	return p
}

// TestEvacuateOneSkipsIneligible covers the inline classification.
func TestEvacuateOneSkipsIneligible(t *testing.T) {
	spec := sandboxspec.SpecRow{SandboxID: "sb"}
	onFailure := &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "jfs"}

	cases := []struct {
		name  string
		req   *types.CreateCubeSandboxReq
		st    *models.SandboxStatus
		pause *pausesnap.Record
		want  string
	}{
		{"never", &types.CreateCubeSandboxReq{RestartPolicy: "Never", Backend: "jfs"}, nil, nil, "restart_policy_never"},
		{"gave_up", onFailure, &models.SandboxStatus{RestartPolicy: "OnFailure", RestartState: "GaveUp"}, nil, "restart_state_gaveup"},
		{"paused", onFailure, &models.SandboxStatus{RestartPolicy: "OnFailure", Phase: "Paused"}, nil, "paused"},
		{"paused-record", onFailure, nil, &pausesnap.Record{Status: pausesnap.StatusReady}, "paused"},
		{"xfs", &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "xfs"}, nil, nil, "backend_not_shared"},
		{"host-mount", &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "jfs",
			Annotations: map[string]string{AnnotationHostDirMount: "/host:/mnt"}}, nil, nil, "host_mount"},
		{"host-dir-volume", &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "jfs",
			Volumes: []*types.Volume{{
				Name: "host-dir",
				VolumeSource: &types.VolumeSource{
					HostDirVolumeSources: &types.HostDirVolumeSources{
						VolumeSources: []*types.HostDirSource{{Name: "host-dir", HostPath: "/data"}},
					},
				},
			}}}, nil, nil, "host_mount"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := evacuateOne(context.Background(), spec, "node-a", true, onePrefetch(tc.req, tc.st, tc.pause, nil))
			require.Equal(t, EvacuateSkipped, item.State)
			require.Equal(t, tc.want, item.Reason)
		})
	}
}

func TestEvacuateOnePlansTemplateAndSnapshot(t *testing.T) {
	spec := sandboxspec.SpecRow{SandboxID: "sb"}
	req := &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "jfs"}

	item := evacuateOne(context.Background(), spec, "node-a", true, onePrefetch(req, nil, nil, nil))
	require.Equal(t, EvacuatePlanned, item.State)
	require.Equal(t, restoreSourceTemplate, item.RestoreSource)

	snap := snapshotsource.Snapshot{
		SnapshotID: "snap-1", Mode: snapshotmode.FsOnly, Backend: "jfs",
		RemoteStatus: constants.RemoteStatusReady, ContainerCount: 1,
	}
	item = evacuateOne(context.Background(), spec, "node-a", true, onePrefetch(req, nil, nil, []snapshotsource.Snapshot{snap}))
	require.Equal(t, EvacuatePlanned, item.State)
	require.Equal(t, restoreSourceSnapshot, item.RestoreSource)
	require.Equal(t, "snap-1", item.SnapshotID)
}
