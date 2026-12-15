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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// stubRedoResumeAtSnapshotting wires every seam runRedoTemplateImageJob
// touches on the resume-at-SNAPSHOTTING path (resumePhase == JobPhaseSnapshotting,
// skipping both the BUILDING_EXT4 and DISTRIBUTING branches) for an EROFS
// artifact. It returns the targets createTemplateReplicasOnNodes received,
// and whether any replica was cleaned up or created.
func stubRedoResumeAtSnapshotting(t *testing.T, templateID, artifactID string, existingReplicas []models.TemplateReplica, targets []*node.Node) (patches *gomonkey.Patches, gotCreateTargets *[]*node.Node, touched *bool) {
	t.Helper()
	return stubRedoResume(t, JobPhaseSnapshotting, RootfsFormatEROFS, templateID, artifactID, existingReplicas, targets)
}

// stubRedoResume is stubRedoResumeAtSnapshotting for any resume phase past
// the build and any artifact rootfs format.
func stubRedoResume(t *testing.T, resumePhase, format, templateID, artifactID string, existingReplicas []models.TemplateReplica, targets []*node.Node) (patches *gomonkey.Patches, gotCreateTargets *[]*node.Node, touched *bool) {
	t.Helper()
	patches = gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	artifact := &models.RootfsArtifact{
		ArtifactID:              artifactID,
		TemplateSpecFingerprint: "fp-" + artifactID,
		RootfsFormat:            format,
		Status:                  ArtifactStatusReady,
		GeneratedRequestJSON:    `{}`,
		ImageConfigJSON:         `{}`,
	}

	patches.ApplyFunc(getTemplateImageJobRecordByID, func(context.Context, string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{
			JobID: "job-snap-format", TemplateID: templateID,
			ResumePhase: resumePhase, ArtifactID: artifactID,
		}, nil
	})
	patches.ApplyFunc(updateTemplateImageJob, func(context.Context, string, map[string]any) error { return nil })
	patches.ApplyFunc(unmarshalTemplateImageJobRequest, func(string) (*types.CreateTemplateFromImageReq, error) {
		return &types.CreateTemplateFromImageReq{
			Request:           &types.Request{RequestID: "req-" + templateID},
			TemplateID:        templateID,
			InstanceType:      cubeboxv1.InstanceType_cubebox.String(),
			WritableLayerSize: "20Gi",
			SourceImageRef:    "docker.io/library/nginx:latest",
		}, nil
	})
	patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
		return existingReplicas, nil
	})
	patches.ApplyFunc(resolveRedoTargets, func(string, *types.RedoTemplateFromImageReq, []models.TemplateReplica) ([]*node.Node, error) {
		return targets, nil
	})
	// Bypass the reusability gate entirely: this test is about format
	// filtering on the snapshotting resume path, not about the gate itself.
	patches.ApplyFunc(rootfsArtifactReusableForRedo, func(context.Context, string) bool { return true })
	patches.ApplyFunc(getRootfsArtifactByID, func(_ context.Context, id string) (*models.RootfsArtifact, error) {
		copy := *artifact
		return &copy, nil
	})
	patches.ApplyFunc(generateTemplateCreateRequest, func(_ context.Context, req *types.CreateTemplateFromImageReq, _ *models.RootfsArtifact, _ DockerImageConfig, _ string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			InstanceType: cubeboxv1.InstanceType_cubebox.String(),
			Annotations:  map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: req.TemplateID},
		}, nil
	})
	origList := listRedoTemplateSandboxes
	t.Cleanup(func() { listRedoTemplateSandboxes = origList })
	listRedoTemplateSandboxes = func(context.Context, *types.ListCubeSandboxReq) *types.ListCubeSandboxRes {
		return &types.ListCubeSandboxRes{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
	}

	var capturedTargets []*node.Node
	called := false
	patches.ApplyFunc(cleanupTemplateReplicasOnNodes, func(context.Context, string, []models.TemplateReplica, []*node.Node, string) error {
		called = true
		return nil
	})
	patches.ApplyFunc(ensureTemplateDefinitionWithOptions, func(context.Context, string, *types.CreateCubeSandboxReq, string, string, definitionCreateOptions) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(createTemplateReplicasOnNodes, func(_ context.Context, _ string, _ *types.CreateCubeSandboxReq, createTargets []*node.Node, _ replicaRunOptions) ([]ReplicaStatus, error) {
		called = true
		capturedTargets = createTargets
		out := make([]ReplicaStatus, len(createTargets))
		for i, n := range createTargets {
			out[i] = ReplicaStatus{NodeID: n.ID(), Status: ReplicaStatusReady}
		}
		return out, nil
	})
	patches.ApplyFunc(refreshTemplateReplicaSummary, func(context.Context, string, string) (string, error) { return "", nil })
	patches.ApplyFunc(GetTemplateInfo, func(_ context.Context, tid string) (*TemplateInfo, error) {
		return &TemplateInfo{TemplateID: tid, Status: StatusReady}, nil
	})
	return patches, &capturedTargets, &called
}

// Resuming a redo job at SNAPSHOTTING skips distribution, the normal place
// targets get narrowed to the nodes that can run the artifact's rootfs
// format. It must still narrow them before replicas are (re)created, so an
// erofs redo on a mixed-capability scope only touches the capable node and
// never leaves the template PARTIALLY_READY over the incapable one.
func TestRunRedoTemplateImageJobSnapshottingFiltersIncapableNodes(t *testing.T) {
	cap1 := capableNode("node-cap", "10.0.0.1")
	incap := incapableNode("node-incap", "10.0.0.2")
	existingReplicas := []models.TemplateReplica{
		{NodeID: "node-cap", Status: ReplicaStatusFailed},
		{NodeID: "node-incap", Status: ReplicaStatusFailed},
	}

	_, gotTargets, called := stubRedoResumeAtSnapshotting(t, "tpl-snap-mixed", "artifact-snap-mixed", existingReplicas, []*node.Node{cap1, incap})

	runRedoTemplateImageJob(context.Background(), "job-snap-format", &types.RedoTemplateFromImageReq{
		Request:    &types.Request{RequestID: "req-redo-snap"},
		TemplateID: "tpl-snap-mixed",
	}, "http://master.example")

	require.True(t, *called)
	require.Len(t, *gotTargets, 1, "createTemplateReplicasOnNodes must have been reached with the capable node only")
	require.Equal(t, "node-cap", (*gotTargets)[0].ID())
}

// When no node in scope can run the format, the redo must fail without
// touching the existing replicas: prepareRedoTemplateReplicas (and therefore
// cleanupTemplateReplicasOnNodes / createTemplateReplicasOnNodes) must never
// be reached, so a redo that cannot proceed is a strict no-op on the
// template's current state rather than a destructive one.
func TestRunRedoTemplateImageJobSnapshottingAllIncapableFailsWithoutTouchingReplicas(t *testing.T) {
	incap := incapableNode("node-incap", "10.0.0.2")
	existingReplicas := []models.TemplateReplica{{NodeID: "node-incap", Status: ReplicaStatusReady}}

	patches, _, called := stubRedoResumeAtSnapshotting(t, "tpl-snap-none", "artifact-snap-none", existingReplicas, []*node.Node{incap})

	var failedMessage string
	var failedStatus string
	patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, values map[string]any) error {
		if s, ok := values["status"]; ok {
			failedStatus, _ = s.(string)
		}
		if m, ok := values["error_message"]; ok {
			failedMessage, _ = m.(string)
		}
		return nil
	})

	runRedoTemplateImageJob(context.Background(), "job-snap-format", &types.RedoTemplateFromImageReq{
		Request:    &types.Request{RequestID: "req-redo-snap-none"},
		TemplateID: "tpl-snap-none",
	}, "http://master.example")

	require.False(t, *called, "no replica cleanup or creation must happen when every node is filtered out")
	require.Equal(t, JobStatusFailed, failedStatus)
	require.Contains(t, failedMessage, "no node in scope reports")
	require.Contains(t, failedMessage, "erofs")
}

// createTemplateReplicasOnNodes is the single choke point every caller
// (redo, sync CreateTemplate, remote build distribution) goes through to
// create node replicas directly via Cubelet RPC, bypassing the scheduler.
// It must filter by format itself, so a caller that forgets to filter
// cannot push a replica onto an incapable node.
func TestCreateTemplateReplicasOnNodesFiltersIncapableNodesGenerically(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	cap1 := capableNode("node-cap", "10.0.0.1")
	incap := incapableNode("node-incap", "10.0.0.2")

	var createdOn []string
	patches.ApplyFunc(templateBuildTargets, func(_ string, _ bool, targets []*node.Node) []*node.Node { return targets })
	patches.ApplyFunc(createReplicaOnNode, func(_ context.Context, n *node.Node, _ string, _ *types.CreateCubeSandboxReq, _ replicaRunOptions) (ReplicaStatus, string) {
		createdOn = append(createdOn, n.ID())
		return ReplicaStatus{NodeID: n.ID(), Status: ReplicaStatusReady}, ""
	})
	patches.ApplyFunc(UpsertReplica, func(context.Context, string, string, ReplicaStatus) error { return nil })

	req := &types.CreateCubeSandboxReq{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Annotations:  map[string]string{constants.CubeAnnotationRootfsFormat: RootfsFormatEROFS},
	}
	_, err := createTemplateReplicasOnNodes(context.Background(), "tpl-generic", req, []*node.Node{cap1, incap}, replicaRunOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"node-cap"}, createdOn, "the incapable node must never receive a replica RPC")
}

// redoJobFailures records the FAILED updates a redo writes.
func redoJobFailures(patches *gomonkey.Patches) *[]map[string]any {
	var failures []map[string]any
	patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, values map[string]any) error {
		if values["status"] == JobStatusFailed {
			failures = append(failures, values)
		}
		return nil
	})
	return &failures
}

// A redo resuming at DISTRIBUTING whose targets cannot run the artifact's
// format fails before it checks or cleans up anything on the nodes.
func TestRunRedoTemplateImageJobDistributingAllIncapableFailsBeforeCleanup(t *testing.T) {
	incap := incapableNode("node-incap", "10.0.0.2")
	patches, _, touched := stubRedoResume(t, JobPhaseDistributing, RootfsFormatEROFS, "tpl-dist-none", "artifact-dist-none",
		[]models.TemplateReplica{{NodeID: "node-incap", Status: ReplicaStatusFailed}}, []*node.Node{incap})
	failures := redoJobFailures(patches)
	patches.ApplyFunc(ensureRedoTemplateNotInUse, func(context.Context, string, string, string, bool, []*node.Node) error {
		t.Fatal("the in-use check must not run when no target can run the format")
		return nil
	})
	patches.ApplyFunc(cleanupRedoArtifactBeforeRedistribute, func(context.Context, string, string, string, []*node.Node) error {
		t.Fatal("old artifact copies must not be cleaned up when no target can run the format")
		return nil
	})
	patches.ApplyFunc(distributeRootfsArtifact, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string) ([]*node.Node, int32, int32, int32, error) {
		t.Fatal("distribution must not run when no target can run the format")
		return nil, 0, 0, 0, nil
	})

	runRedoTemplateImageJob(context.Background(), "job-snap-format", &types.RedoTemplateFromImageReq{
		Request:    &types.Request{RequestID: "req-redo-dist-none"},
		TemplateID: "tpl-dist-none",
	}, "http://master.example")

	require.False(t, *touched)
	require.Len(t, *failures, 1)
	require.Contains(t, (*failures)[0]["error_message"], "no node in scope reports")
}

// Distribution resolves its own scope; when the format filter leaves it
// empty it reports ErrNoRootfsFormatNodes with expected 0. The redo must fail
// instead of carrying on with no targets and finishing having done nothing.
func TestRunRedoTemplateImageJobDistributingFailsWhenDistributionFindsNoCapableNode(t *testing.T) {
	cap1 := capableNode("node-cap", "10.0.0.1")
	incap := incapableNode("node-incap", "10.0.0.2")
	patches, _, touched := stubRedoResume(t, JobPhaseDistributing, RootfsFormatEROFS, "tpl-dist-empty", "artifact-dist-empty",
		nil, []*node.Node{cap1, incap})
	failures := redoJobFailures(patches)
	var inUseTargets, cleanupTargets []string
	patches.ApplyFunc(ensureRedoTemplateNotInUse, func(_ context.Context, _, _, _ string, _ bool, targets []*node.Node) error {
		for _, n := range targets {
			inUseTargets = append(inUseTargets, n.ID())
		}
		return nil
	})
	patches.ApplyFunc(cleanupRedoArtifactBeforeRedistribute, func(_ context.Context, _, _, _ string, targets []*node.Node) error {
		for _, n := range targets {
			cleanupTargets = append(cleanupTargets, n.ID())
		}
		return nil
	})
	patches.ApplyFunc(distributeRootfsArtifact, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string) ([]*node.Node, int32, int32, int32, error) {
		return nil, 0, 0, 0, fmt.Errorf("%w: no node in scope reports cubelet-rootfs-formats=erofs", ErrNoRootfsFormatNodes)
	})

	runRedoTemplateImageJob(context.Background(), "job-snap-format", &types.RedoTemplateFromImageReq{
		Request:    &types.Request{RequestID: "req-redo-dist-empty"},
		TemplateID: "tpl-dist-empty",
	}, "http://master.example")

	require.Equal(t, []string{"node-cap"}, inUseTargets, "only the capable node is checked")
	require.Equal(t, []string{"node-cap"}, cleanupTargets, "only the capable node is cleaned up")
	require.False(t, *touched, "no replica may be cleaned up or created after distribution found no node")
	require.Len(t, *failures, 1)
	require.Equal(t, JobPhaseDistributing, (*failures)[0]["phase"])
	require.Contains(t, (*failures)[0]["error_message"], "cubelet-rootfs-formats=erofs")
}

// An ext4 redo keeps every target, capable of EROFS or not, and a
// distribution with no expected nodes behaves as it did before formats.
func TestRunRedoTemplateImageJobDistributingExt4KeepsEveryTarget(t *testing.T) {
	incap := incapableNode("node-incap", "10.0.0.2")
	patches, gotTargets, _ := stubRedoResume(t, JobPhaseDistributing, RootfsFormatExt4, "tpl-dist-ext4", "artifact-dist-ext4",
		nil, []*node.Node{incap})
	failures := redoJobFailures(patches)
	var inUseTargets []string
	patches.ApplyFunc(ensureRedoTemplateNotInUse, func(_ context.Context, _, _, _ string, _ bool, targets []*node.Node) error {
		for _, n := range targets {
			inUseTargets = append(inUseTargets, n.ID())
		}
		return nil
	})
	patches.ApplyFunc(cleanupRedoArtifactBeforeRedistribute, func(context.Context, string, string, string, []*node.Node) error { return nil })
	patches.ApplyFunc(distributeRootfsArtifact, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string) ([]*node.Node, int32, int32, int32, error) {
		return []*node.Node{incap}, 1, 1, 0, nil
	})

	runRedoTemplateImageJob(context.Background(), "job-snap-format", &types.RedoTemplateFromImageReq{
		Request:    &types.Request{RequestID: "req-redo-dist-ext4"},
		TemplateID: "tpl-dist-ext4",
	}, "http://master.example")

	// Checked before redistribution and again before the replicas are rebuilt.
	require.NotEmpty(t, inUseTargets)
	for _, id := range inUseTargets {
		require.Equal(t, "node-incap", id)
	}
	require.Empty(t, *failures)
	require.Len(t, *gotTargets, 1)
	require.Equal(t, "node-incap", (*gotTargets)[0].ID())
}
