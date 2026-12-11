// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
)

// The sync CreateTemplate path no longer filters targets itself: it relies
// entirely on createTemplateReplicasOnNodes to do it. This exercises that
// delegation end to end, with only the node resolution and the lowest-level
// replica RPC seams stubbed, so the real filtering code runs.
func TestCreateTemplateFiltersIncapableNodesForErofs(t *testing.T) {
	origDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = origDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	cap1 := capableNode("node-cap", "10.0.0.1")
	incap := incapableNode("node-incap", "10.0.0.2")

	req := &sandboxtypes.CreateCubeSandboxReq{
		Request:      &sandboxtypes.Request{RequestID: "req-ct-erofs"},
		InstanceType: "cubebox",
		Annotations: map[string]string{
			"cube.master.appsnapshot.template.id":      "tpl-ct-erofs",
			"cube.master.appsnapshot.template.version": "v2",
			constants.CubeAnnotationRootfsFormat:       RootfsFormatEROFS,
		},
	}

	patches.ApplyFunc(NormalizeRequest, func(in *sandboxtypes.CreateCubeSandboxReq) (*sandboxtypes.CreateCubeSandboxReq, string, error) {
		return in, "tpl-ct-erofs", nil
	})
	patches.ApplyFunc(normalizeStoredTemplateRequest, func(in *sandboxtypes.CreateCubeSandboxReq, _ bool) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return in, nil
	})
	patches.ApplyFunc(createDefinition, func(context.Context, string, *sandboxtypes.CreateCubeSandboxReq, string, string) error {
		return nil
	})
	patches.ApplyFunc(setTemplateRequestCache, func(string, *sandboxtypes.CreateCubeSandboxReq) error { return nil })
	patches.ApplyFunc(resolveTemplateNodes, func(string, []string) ([]*node.Node, error) {
		return []*node.Node{cap1, incap}, nil
	})
	patches.ApplyFunc(templateBuildTargets, func(_ string, _ bool, targets []*node.Node) []*node.Node { return targets })
	var createdOn []string
	patches.ApplyFunc(createReplicaOnNode, func(_ context.Context, n *node.Node, _ string, _ *sandboxtypes.CreateCubeSandboxReq, _ replicaRunOptions) (ReplicaStatus, string) {
		createdOn = append(createdOn, n.ID())
		return ReplicaStatus{NodeID: n.ID(), Status: ReplicaStatusReady}, ""
	})
	patches.ApplyFunc(UpsertReplica, func(context.Context, string, string, ReplicaStatus) error { return nil })
	patches.ApplyFunc(finalizeTemplateReplicas, func(_ context.Context, templateID, jobID, instanceType, version string, replicas []ReplicaStatus) (*TemplateInfo, string, error) {
		return &TemplateInfo{TemplateID: templateID, InstanceType: instanceType, Version: version, Replicas: replicas}, "", nil
	})
	patches.ApplyFunc(cleanupTemplateReplicas, func(context.Context, string) error { return nil })
	patches.ApplyFunc(cleanupTemplateMetadata, func(context.Context, string) error { return nil })

	info, err := CreateTemplate(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, []string{"node-cap"}, createdOn, "the incapable node must never receive a replica RPC")
}

// All nodes in scope unable to run erofs must fail CreateTemplate with
// ErrNoRootfsFormatNodes and must not leave the definition it tentatively
// created behind (the deferred cleanup must fire).
func TestCreateTemplateAllIncapableFailsAndCleansUpDefinition(t *testing.T) {
	origDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = origDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	incap := incapableNode("node-incap", "10.0.0.2")

	req := &sandboxtypes.CreateCubeSandboxReq{
		Request:      &sandboxtypes.Request{RequestID: "req-ct-erofs-none"},
		InstanceType: "cubebox",
		Annotations: map[string]string{
			"cube.master.appsnapshot.template.id":      "tpl-ct-erofs-none",
			"cube.master.appsnapshot.template.version": "v2",
			constants.CubeAnnotationRootfsFormat:       RootfsFormatEROFS,
		},
	}

	patches.ApplyFunc(NormalizeRequest, func(in *sandboxtypes.CreateCubeSandboxReq) (*sandboxtypes.CreateCubeSandboxReq, string, error) {
		return in, "tpl-ct-erofs-none", nil
	})
	patches.ApplyFunc(normalizeStoredTemplateRequest, func(in *sandboxtypes.CreateCubeSandboxReq, _ bool) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return in, nil
	})
	patches.ApplyFunc(createDefinition, func(context.Context, string, *sandboxtypes.CreateCubeSandboxReq, string, string) error {
		return nil
	})
	patches.ApplyFunc(setTemplateRequestCache, func(string, *sandboxtypes.CreateCubeSandboxReq) error { return nil })
	patches.ApplyFunc(resolveTemplateNodes, func(string, []string) ([]*node.Node, error) {
		return []*node.Node{incap}, nil
	})

	cleanedReplicas, cleanedMetadata := false, false
	patches.ApplyFunc(cleanupTemplateReplicas, func(context.Context, string) error { cleanedReplicas = true; return nil })
	patches.ApplyFunc(cleanupTemplateMetadata, func(context.Context, string) error { cleanedMetadata = true; return nil })

	_, err := CreateTemplate(context.Background(), req)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoRootfsFormatNodes))
	require.True(t, cleanedReplicas, "the tentatively created definition's replicas must be cleaned up")
	require.True(t, cleanedMetadata, "the tentatively created definition's metadata must be cleaned up")
}
