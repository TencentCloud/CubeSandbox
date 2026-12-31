// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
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

func TestLocalTemplateShimPinOverridesCaller(t *testing.T) {
	key := constants.CubeAnnotationComponentCubeShimVersion
	configured := &types.CreateCubeSandboxReq{Annotations: map[string]string{key: "operator-shim"}}
	requested := &types.CreateCubeSandboxReq{Annotations: map[string]string{key: "caller-shim"}}
	applyTemplateAnnotationsAndLabels(configured, requested)
	injectReplicaComponentVersionAnnotations(requested.Annotations, templatecenter.ReplicaStatus{ShimVersion: "replica-shim"})
	require.Equal(t, "operator-shim", requested.Annotations[key])
}

// Exercise the actual kind dispatch, template merge and pre-scheduling replica
// binding. Template replica versions are injected post-scheduling by sandbox.
func TestMasterShimBindingCreateFlow(t *testing.T) {
	for _, tc := range []struct {
		name, kind, pin, replica, want string
	}{
		{"template_operator", templatecenter.TemplateKindTemplate, "operator-shim", "replica-shim", "operator-shim"},
		{"template_replica_deferred", templatecenter.TemplateKindTemplate, "", "replica-shim", ""},
		{"snapshot_replica", templatecenter.TemplateKindSnapshot, "saved-shim", "replica-shim", "replica-shim"},
		{"snapshot_unbound", templatecenter.TemplateKindSnapshot, "saved-shim", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			key := constants.CubeAnnotationComponentCubeShimVersion
			patches.ApplyFunc(templatecenter.GetTemplateRequest, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				return &types.CreateCubeSandboxReq{Backend: "xfs", Annotations: map[string]string{key: tc.pin}}, nil
			})
			patches.ApplyFunc(templatecenter.GetTemplateKind, func(context.Context, string) (string, error) { return tc.kind, nil })
			patches.ApplyFunc(templatecenter.EnsureTemplateLocalityReady, func(context.Context, string, string) error { return nil })
			oldSource, oldReady := getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn
			oldSnapshot, oldTemplate := resolveSnapshotReadyReplicaFn, resolveTemplateReadyReplicaFn
			defer func() {
				getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn = oldSource, oldReady
				resolveSnapshotReadyReplicaFn, resolveTemplateReadyReplicaFn = oldSnapshot, oldTemplate
			}()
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

func TestRuntimeCAAnnotationsOnlyComeFromTrustedTemplate(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			trusted := &types.CreateCubeSandboxReq{Annotations: map[string]string{constants.CubeAnnotationComponentEnvdVersion: "0.5.11"}}
			if enabled {
				trusted.Annotations[constants.CubeAnnotationRuntimeCAEnv] = `{"SSL_CERT_FILE":"/trusted"}`
			}
			req := &types.CreateCubeSandboxReq{Annotations: map[string]string{
				constants.CubeAnnotationRuntimeCAEnv:      `{"SSL_CERT_FILE":"/forged"}`,
				constants.CubeAnnotationCreateTimeEnvVars: `{"FORGED":"1"}`,
			}, CreateTimeEnvVars: map[string]string{"USER_OVERRIDE": "kept"}}
			if snapshot {
				applySnapshotTemplateAnnotationsAndLabels(trusted, req)
			} else {
				applyTemplateAnnotationsAndLabels(trusted, req)
			}
			require.Equal(t, trusted.Annotations[constants.CubeAnnotationRuntimeCAEnv], req.Annotations[constants.CubeAnnotationRuntimeCAEnv])
			require.NotContains(t, req.Annotations, constants.CubeAnnotationCreateTimeEnvVars)
			require.Equal(t, "0.5.11", req.Annotations[constants.CubeAnnotationComponentEnvdVersion])
			require.Equal(t, "kept", req.CreateTimeEnvVars["USER_OVERRIDE"])
		}
	}
	// Legacy/opt-out configurations may carry no annotations at all.
	req := &types.CreateCubeSandboxReq{Annotations: map[string]string{constants.CubeAnnotationRuntimeCAEnv: "forged"}}
	applyTemplateAnnotationsAndLabels(&types.CreateCubeSandboxReq{}, req)
	require.NotContains(t, req.Annotations, constants.CubeAnnotationRuntimeCAEnv)
}

func TestSnapshotEnvironmentPreservesInheritedOverrides(t *testing.T) {
	source := &types.CreateCubeSandboxReq{CreateTimeEnvVars: map[string]string{"SSL_CERT_FILE": "/source", "USER": "kept"}}
	for _, changed := range []bool{false, true} {
		req := &types.CreateCubeSandboxReq{}
		if changed {
			req.CreateTimeEnvVars = map[string]string{"SSL_CERT_FILE": ""}
		}
		applySnapshotTemplateAnnotationsAndLabels(source, req)
		require.Equal(t, "kept", req.CreateTimeEnvVars["USER"])
		want := "/source"
		if changed {
			want = ""
		}
		require.Equal(t, want, req.CreateTimeEnvVars["SSL_CERT_FILE"])
		require.Equal(t, "/source", source.CreateTimeEnvVars["SSL_CERT_FILE"])
	}
}

func TestBindSnapshotCreateReplicaFsOnlyOmitsKernelVersion(t *testing.T) {
	oldSource, oldReady := getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn
	oldReplica := resolveSnapshotReadyReplicaFn
	defer func() {
		getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn = oldSource, oldReady
		resolveSnapshotReadyReplicaFn = oldReplica
	}()

	ensureSnapshotReadyForNewUseFn = func(context.Context, string) error { return nil }
	resolveSnapshotReadyReplicaFn = func(context.Context, string, string) (templatecenter.ReplicaStatus, error) {
		return templatecenter.ReplicaStatus{
			NodeID:            "node-a",
			GuestImageVersion: "img-1",
			AgentVersion:      "agent-1",
			KernelVersion:     "kern-bm",
			ShimVersion:       "shim-1",
		}, nil
	}

	for _, tc := range []struct {
		name       string
		mode       snapshotmode.Mode
		wantKernel string
	}{
		{name: "fs_only_omits_kernel", mode: snapshotmode.FsOnly, wantKernel: ""},
		{name: "full_keeps_kernel", mode: snapshotmode.Full, wantKernel: "kern-bm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getSnapshotRestoreSourceFn = func(context.Context, string) (*templatecenter.RestoreSource, error) {
				return &templatecenter.RestoreSource{
					SnapshotID:   "snap-1",
					Backend:      "xfs",
					Mode:         tc.mode,
					OriginNodeID: "node-a",
					OriginNodeIP: "127.0.0.1",
				}, nil
			}
			req := &types.CreateCubeSandboxReq{Annotations: map[string]string{}}
			require.NoError(t, bindSnapshotCreateReplica(context.Background(), "snap-1", req))
			require.Equal(t, "img-1", req.Annotations[constants.CubeAnnotationComponentCubeImageVersion])
			require.Equal(t, "agent-1", req.Annotations[constants.CubeAnnotationComponentCubeAgentVersion])
			require.Equal(t, "shim-1", req.Annotations[constants.CubeAnnotationComponentCubeShimVersion])
			require.Equal(t, tc.wantKernel, req.Annotations[constants.CubeAnnotationComponentCubeKernelVersion])
		})
	}
}

func TestDealCubeboxCreateReqSnapshotFsOnlyDropsStoredKernelAnnotation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       snapshotmode.Mode
		wantKernel string
	}{
		{name: "fs_only_drops_stored_kernel", mode: snapshotmode.FsOnly, wantKernel: ""},
		{name: "full_keeps_stored_kernel", mode: snapshotmode.Full, wantKernel: "kern-from-source-spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(templatecenter.GetTemplateRequest, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				return &types.CreateCubeSandboxReq{
					Backend: "xfs",
					Annotations: map[string]string{
						constants.CubeAnnotationComponentCubeKernelVersion: "kern-from-source-spec",
						constants.CubeAnnotationComponentCubeImageVersion:  "img-1",
						constants.CubeAnnotationComponentCubeAgentVersion:  "agent-1",
					},
				}, nil
			})
			patches.ApplyFunc(templatecenter.GetTemplateKind, func(context.Context, string) (string, error) {
				return templatecenter.TemplateKindSnapshot, nil
			})
			patches.ApplyFunc(templatecenter.EnsureTemplateLocalityReady, func(context.Context, string, string) error { return nil })

			oldSource, oldReady := getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn
			oldReplica := resolveSnapshotReadyReplicaFn
			defer func() {
				getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn = oldSource, oldReady
				resolveSnapshotReadyReplicaFn = oldReplica
			}()
			getSnapshotRestoreSourceFn = func(context.Context, string) (*templatecenter.RestoreSource, error) {
				return &templatecenter.RestoreSource{
					SnapshotID:   "snap-1",
					Backend:      "xfs",
					Mode:         tc.mode,
					OriginNodeID: "node-a",
					OriginNodeIP: "127.0.0.1",
				}, nil
			}
			ensureSnapshotReadyForNewUseFn = func(context.Context, string) error { return nil }
			resolveSnapshotReadyReplicaFn = func(context.Context, string, string) (templatecenter.ReplicaStatus, error) {
				return templatecenter.ReplicaStatus{
					NodeID:            "node-a",
					GuestImageVersion: "img-1",
					AgentVersion:      "agent-1",
					KernelVersion:     "kern-from-replica",
					ShimVersion:       "shim-1",
				}, nil
			}

			req := &types.CreateCubeSandboxReq{Annotations: map[string]string{}}
			require.NoError(t, dealCubeboxCreateReqWithTemplateCenter(context.Background(), "snap-1", req))
			require.Equal(t, "img-1", req.Annotations[constants.CubeAnnotationComponentCubeImageVersion])
			require.Equal(t, "agent-1", req.Annotations[constants.CubeAnnotationComponentCubeAgentVersion])
			require.Equal(t, tc.wantKernel, req.Annotations[constants.CubeAnnotationComponentCubeKernelVersion])
		})
	}
}
