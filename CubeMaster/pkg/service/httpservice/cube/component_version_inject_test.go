// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

func TestInjectReplicaComponentVersionAnnotationsIncludesShim(t *testing.T) {
	annotations := map[string]string{}
	injectReplicaComponentVersionAnnotations(annotations, templatecenter.ReplicaStatus{
		GuestImageVersion: "img-1",
		AgentVersion:      "agent-1",
		KernelVersion:     "kern-1",
		ShimVersion:       "shim-1",
	})
	require.Equal(t, "img-1", annotations[constants.CubeAnnotationComponentCubeImageVersion])
	require.Equal(t, "agent-1", annotations[constants.CubeAnnotationComponentCubeAgentVersion])
	require.Equal(t, "kern-1", annotations[constants.CubeAnnotationComponentCubeKernelVersion])
	require.Equal(t, "shim-1", annotations[constants.CubeAnnotationComponentCubeShimVersion])
}

// The template-level pins refreshed after a redo (templatecenter) and the
// per-replica pins merged at Create (injectReplicaComponentVersionAnnotations)
// must describe the same components. Drift makes one side silently stale: a
// component injected here but absent from the template pin list keeps its
// first-build value forever, and vice versa.
func TestComponentVersionAnnotationSetMatchesTemplatePins(t *testing.T) {
	injected := map[string]string{}
	injectReplicaComponentVersionAnnotations(injected, templatecenter.ReplicaStatus{
		GuestImageVersion: "img-1",
		AgentVersion:      "agent-1",
		KernelVersion:     "kern-1",
		ShimVersion:       "shim-1",
	})
	pins := templatecenter.TemplateComponentPinAnnotations()
	require.Len(t, injected, len(pins), "injector and template pins must cover the same annotations")
	for _, key := range pins {
		_, ok := injected[key]
		require.True(t, ok, "template pin %q is not injected at Create", key)
		delete(injected, key)
	}
	require.Empty(t, injected, "injected annotations without a template pin: %v", injected)
}

func TestLocalTemplateShimPinOverridesCaller(t *testing.T) {
	key := constants.CubeAnnotationComponentCubeShimVersion
	configured := &types.CreateCubeSandboxReq{Annotations: map[string]string{key: "operator-shim"}}
	requested := &types.CreateCubeSandboxReq{Annotations: map[string]string{key: "caller-shim"}}
	applyTemplateAnnotationsAndLabels(configured, requested)
	injectReplicaComponentVersionAnnotations(requested.Annotations, templatecenter.ReplicaStatus{ShimVersion: "replica-shim"})
	require.Equal(t, "operator-shim", requested.Annotations[key])
}

// Exercise the actual kind dispatch, template merge and replica injection.
func TestMasterShimBindingCreateFlow(t *testing.T) {
	for _, tc := range []struct {
		name, kind, pin, replica, want string
	}{
		{"template_operator", templatecenter.TemplateKindTemplate, "operator-shim", "replica-shim", "operator-shim"},
		{"template_replica", templatecenter.TemplateKindTemplate, "", "replica-shim", "replica-shim"},
		{"snapshot_replica", templatecenter.TemplateKindSnapshot, "saved-shim", "replica-shim", "replica-shim"},
		{"snapshot_unbound", templatecenter.TemplateKindSnapshot, "saved-shim", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := constants.CubeAnnotationComponentCubeShimVersion
			oldGetTemplateRequest := getTemplateRequestFn
			oldGetTemplateKind := createSandboxGetTemplateKindFn
			oldEnsureLocality := ensureTemplateLocalityReadyFn
			oldSource, oldReady := getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn
			oldSnapshot, oldTemplate := resolveSnapshotReadyReplicaFn, resolveTemplateReadyReplicaFn
			defer func() {
				getTemplateRequestFn = oldGetTemplateRequest
				createSandboxGetTemplateKindFn = oldGetTemplateKind
				ensureTemplateLocalityReadyFn = oldEnsureLocality
				getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn = oldSource, oldReady
				resolveSnapshotReadyReplicaFn, resolveTemplateReadyReplicaFn = oldSnapshot, oldTemplate
			}()
			getTemplateRequestFn = func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				return &types.CreateCubeSandboxReq{Backend: "xfs", Annotations: map[string]string{key: tc.pin}}, nil
			}
			createSandboxGetTemplateKindFn = func(context.Context, string) (string, error) { return tc.kind, nil }
			ensureTemplateLocalityReadyFn = func(context.Context, string, string) error { return nil }
			getSnapshotRestoreSourceFn = func(context.Context, string) (*templatecenter.RestoreSource, error) {
				return &templatecenter.RestoreSource{Backend: "xfs", OriginNodeID: "node-a", OriginNodeIP: "127.0.0.1"}, nil
			}
			ensureSnapshotReadyForNewUseFn = func(context.Context, string) error { return nil }
			replica := func(context.Context, string, string) (templatecenter.ReplicaStatus, error) {
				return templatecenter.ReplicaStatus{NodeID: "node-a", ShimVersion: tc.replica}, nil
			}
			resolveSnapshotReadyReplicaFn = replica
			resolveTemplateReadyReplicaFn = replica
			req := &types.CreateCubeSandboxReq{Annotations: map[string]string{key: "caller-shim"}}
			require.NoError(t, dealCubeboxCreateReqWithTemplateCenter(context.Background(), "template-a", req))
			require.Equal(t, tc.want, req.Annotations[key])
		})
	}
}
