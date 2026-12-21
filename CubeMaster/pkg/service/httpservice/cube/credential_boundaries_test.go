// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	api "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	ec "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func credentialSource() *types.CreateCubeSandboxReq {
	ph := "cube_ph_" + strings.Repeat("a", 64)
	return &types.CreateCubeSandboxReq{
		CreateTimeEnvVars: map[string]string{"KEY": ph, "KEEP": "demo"},
		CubeNetworkConfig: &types.CubeNetworkConfig{
			Rules:       []*types.EgressRule{{Action: &types.EgressRuleAction{Allow: true}}},
			Credentials: []*api.AgentCredential{{Name: "KEY", Secret: "dynamic-marker", Placeholder: ph, AllowedHosts: []string{"api.test"}, Header: true}},
		},
	}
}

// Exercise the HTTP handlers with a canonical spec captured at the node
// boundary. Only scheduling, the asynchronous jobs and storage are stubbed.
func TestTemplateAndSnapshotCredentialBoundaries(t *testing.T) {
	for _, kind := range []string{"static", "dynamic"} {
		t.Run(kind, func(t *testing.T) { testCredentialLifecycle(t, kind) })
	}
}

func testCredentialLifecycle(t *testing.T, kind string) {
	registerKnownSandboxTestID(t)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) { return &node.Node{InsID: "node-1", IP: ip}, true })
	source := credentialSource()
	source.Request = &types.Request{RequestID: "credential-create"}
	source.Annotations = map[string]string{constants.CubeAnnotationCreateTimeEnvVars: "cube_ph_serialized"}
	source.CreateTimeEnvVars["REVOKED"] = "cube_ph_old"
	if kind == "static" {
		source.CubeNetworkConfig.Credentials = nil
		source.CubeNetworkConfig.Rules[0].Action.Inject = []*types.EgressRuleInject{{Header: "Authorization", Secret: "static-marker"}}
	}
	body, err := json.Marshal(source)
	require.NoError(t, err)
	var stored *types.CreateCubeSandboxReq
	patches.ApplyGlobalVar(&createSandboxDealCubeboxCreateReqWithTemplateFn, func(context.Context, *types.CreateCubeSandboxReq) error { return nil })
	patches.ApplyGlobalVar(&createSandboxRunFn, func(_ context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		var err error
		stored, err = sandboxspec.CanonicalizeRequest(req)
		require.NoError(t, err)
		return &types.CreateCubeSandboxRes{SandboxID: knownSandboxTestID, Ret: &types.Ret{RetCode: 200}}
	})
	created := createSandbox(httptest.NewRequest("POST", "/cube/sandbox", bytes.NewReader(body)), &CubeLog.RequestTrace{})
	require.NotNil(t, stored)
	before, err := json.Marshal(stored)
	require.NoError(t, err)
	require.Contains(t, string(before), kind+"-marker")
	var savedTemplate, savedSnapshot *types.CreateCubeSandboxReq
	withCommitStub(t, func(_ context.Context, _, id, _, _, tpl string, _ *types.CreateCubeSandboxReq) (*types.TemplateImageJobInfo, error) {
		require.Equal(t, knownSandboxTestID, id)
		savedTemplate = stored
		return &types.TemplateImageJobInfo{JobID: "job-1", TemplateID: tpl}, nil
	})
	post := func(path string) *http.Request {
		return httptest.NewRequest("POST", path, strings.NewReader(`{"requestID":"req-1","sandbox_id":"`+knownSandboxTestID+`"}`))
	}
	commit := invokeCommitHandler(t, post("/cube/sandbox/commit"), &CubeLog.RequestTrace{})
	require.Equal(t, 200, commit.Ret.RetCode)
	patches.ApplyGlobalVar(&resolveSnapshotHostFn, func(context.Context, string, string) (string, string, error) { return "node-1", "10.0.0.1", nil })
	patches.ApplyGlobalVar(&createSnapshotFn, func(_ context.Context, _, id, _, _, _, _ string, _ snapshotmode.Mode, _ int64) (*types.TemplateImageJobInfo, error) {
		require.Equal(t, knownSandboxTestID, id)
		savedSnapshot = stored
		return &types.TemplateImageJobInfo{TemplateID: "snap-1", JobID: "op-1", Status: "READY"}, nil
	})
	patches.ApplyGlobalVar(&getSnapshotInfoFn, func(_ context.Context, id string, include bool) (*templatecenter.SnapshotInfo, error) {
		info := &templatecenter.SnapshotInfo{SnapshotID: id, Status: "READY"}
		if include {
			info.CreateRequest = savedSnapshot
		}
		return info, nil
	})
	snapshot := createSnapshot(post("/cube/snapshot"), &CubeLog.RequestTrace{}).(*snapshotResponse)
	require.Equal(t, 200, snapshot.Ret.RetCode)
	patches.ApplyGlobalVar(&resolveTemplateIdentifierFn, func(_ context.Context, id string) (string, error) { return id, nil })
	patches.ApplyGlobalVar(&getTemplateInfoFn, func(_ context.Context, id string) (*templatecenter.TemplateInfo, error) {
		return &templatecenter.TemplateInfo{TemplateID: id}, nil
	})
	patches.ApplyGlobalVar(&getTemplateRequestFn, func(context.Context, string) (*types.CreateCubeSandboxReq, error) { return savedTemplate, nil })
	req := httptest.NewRequest("GET", "/cube/template?include_request=true&template_id="+commit.TemplateID, nil)
	snapReq := httptest.NewRequest("GET", "/cube/snapshot/snap-1?include_request=true", nil)
	templateDetail := getTemplate(req, &CubeLog.RequestTrace{})
	snapshotDetail := getSnapshot(snapReq, &CubeLog.RequestTrace{}, snapshot.Snapshot.SnapshotID)
	for _, resp := range []any{created, commit, snapshot, templateDetail, snapshotDetail} {
		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "marker")
		require.NotContains(t, string(raw), "cube_ph_")
	}
	for _, resp := range []any{templateDetail, snapshotDetail} {
		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		require.Contains(t, string(raw), "demo")
	}
	after, err := json.Marshal(stored)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

func TestCredentialPreviewRedaction(t *testing.T) {
	original := credentialSource()
	original.Request = &types.Request{RequestID: "preview"}
	raw, err := json.Marshal(original)
	require.NoError(t, err)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyGlobalVar(&previewConstructCubeletReqFn, func(_ context.Context, req *types.CreateCubeSandboxReq) (*api.RunCubeSandboxRequest, error) {
		require.Equal(t, "dynamic-marker", req.CubeNetworkConfig.Credentials[0].Secret)
		return &api.RunCubeSandboxRequest{CubeNetworkConfig: &api.CubeNetworkConfig{Credentials: req.CubeNetworkConfig.Credentials}, Annotations: map[string]string{constants.CubeAnnotationCreateTimeEnvVars: "cube_ph_serialized"}}, nil
	})
	var fail bool
	patches.ApplyGlobalVar(&previewDealCubeboxCreateReqWithTemplateFn, func(context.Context, *types.CreateCubeSandboxReq) error {
		if fail {
			return errors.New("rejected policy")
		}
		return nil
	})
	for _, fail = range []bool{false, true} {
		req := httptest.NewRequest("POST", "/cube/sandbox/preview", bytes.NewReader(raw))
		resp := previewSandbox(req, &CubeLog.RequestTrace{}).(*sandboxPreviewResponse)
		require.Equal(t, fail, resp.Ret.RetCode != 200)
		encoded, err := json.Marshal(resp)
		require.NoError(t, err)
		require.Contains(t, string(encoded), "demo")
		require.NotContains(t, string(encoded), "marker")
		require.NotContains(t, string(encoded), "cube_ph_")
	}
}

func TestCredentialForkAndSnapshotIsolation(t *testing.T) {
	ctx := context.Background()
	source, snap := credentialSource(), credentialSource()
	source.CubeNetworkConfig.Credentials[0].Secret = "rotated"
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(templatecenter.GetTemplateRequest, func(context.Context, string) (*types.CreateCubeSandboxReq, error) { return snap, nil })
	var child *types.CreateCubeSandboxReq
	patches.ApplyFunc(sandboxspec.Get, func(_ context.Context, id string) (*types.CreateCubeSandboxReq, error) {
		if id == knownSandboxTestID {
			return sandboxspec.CanonicalizeRequest(child)
		}
		return source, nil
	})
	patches.ApplyFunc(templatecenter.RegisterSnapshotRuntimeRefForCreatedSandbox, func(context.Context, string, string, string, string) error { return nil })
	inputs, err := inheritedForkInputs(ctx, "src", "snap-1")
	require.NoError(t, err)
	deal, run := forkDealCubeboxCreateReqWithTemplateFn, forkCreateSandboxRunFn
	t.Cleanup(func() { forkDealCubeboxCreateReqWithTemplateFn, forkCreateSandboxRunFn = deal, run })
	forkDealCubeboxCreateReqWithTemplateFn = func(_ context.Context, req *types.CreateCubeSandboxReq) error {
		applySnapshotTemplateAnnotationsAndLabels(snap, req)
		return mergeTemplateNetwork(snap, req)
	}
	forkCreateSandboxRunFn = func(_ context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		child = req
		return &types.CreateCubeSandboxRes{SandboxID: knownSandboxTestID, Ret: &types.Ret{RetCode: 200}}
	}
	derived, failure := singleForkDerive(ctx, "test", "snap-1", nil, inputs, "", snapshotmode.Full)
	require.Nil(t, failure)
	require.Equal(t, knownSandboxTestID, derived.SandboxID)
	require.NotNil(t, child)
	require.Len(t, child.CubeNetworkConfig.Credentials, 1)
	binding := child.CubeNetworkConfig.Credentials[0]
	require.Equal(t, child.CreateTimeEnvVars["KEY"], binding.Placeholder)
	require.Equal(t, "rotated", binding.Secret)
	require.NotSame(t, source.CubeNetworkConfig.Credentials[0], binding)
	// Drive the real name-based network update using the derived spec.
	registerKnownSandboxTestID(t)
	patches.ApplyFuncReturn(pausesnap.GetBySandbox, nil, pausesnap.ErrNotFound)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) { return &node.Node{InsID: "node-1", IP: ip}, true })
	patches.ApplyFunc(localcache.IsCachedNodeRoutable, func(string, string) bool { return true })
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(string) string { return "127.0.0.1:1" })
	var installed *api.CubeNetworkConfig
	patches.ApplyFunc(cubelet.Update, func(_ context.Context, _ string, req *api.UpdateCubeSandboxRequest) (*api.UpdateCubeSandboxResponse, error) {
		installed = req.CubeNetworkConfig
		return &api.UpdateCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_Success}}, nil
	})
	patches.ApplyFunc(sandboxspec.Put, func(_ context.Context, id string, spec *types.CreateCubeSandboxReq, _ sandboxspec.PutOptions) error {
		require.Equal(t, knownSandboxTestID, id)
		child = spec
		return nil
	})
	next := child.CubeNetworkConfig.DeepCopy()
	next.Credentials[0].Placeholder = ""
	next.Credentials[0].Secret = "child-only"
	updated := sandbox.UpdateNetwork(ctx, &types.UpdateNetworkRequest{RequestID: "rotate", SandboxID: derived.SandboxID, CubeNetworkConfig: next})
	require.Equal(t, 200, updated.Ret.RetCode, updated.Ret.RetMsg)
	require.Len(t, installed.GetCredentials(), 1)
	require.Equal(t, binding.Placeholder, installed.Credentials[0].Placeholder)
	require.Equal(t, "child-only", installed.Credentials[0].Secret)
	require.Equal(t, "child-only", child.CubeNetworkConfig.Credentials[0].Secret)
	require.Equal(t, "rotated", source.CubeNetworkConfig.Credentials[0].Secret)
	require.Equal(t, "dynamic-marker", snap.CubeNetworkConfig.Credentials[0].Secret)
	for _, cfg := range []*types.CubeNetworkConfig{nil, {AllowOut: []string{"api.test"}}} {
		ordinary := &types.CreateCubeSandboxReq{CubeNetworkConfig: cfg}
		require.NoError(t, mergeTemplateNetwork(snap, ordinary))
		require.Empty(t, ordinary.CubeNetworkConfig.Credentials)
	}
	source.CredentialRevocationPending = true
	_, err = inheritedForkInputs(ctx, "src", "snap-1")
	require.Error(t, err)
	source.CredentialRevocationPending = false
	source.CubeNetworkConfig.Credentials = nil
	revoked, err := inheritedForkInputs(ctx, "src", "snap-1")
	require.NoError(t, err)
	require.Empty(t, revoked.credentials)
	require.NotContains(t, revoked.envVars, "KEY")
}

func TestForkDoesNotReplayRevokedPlaceholders(t *testing.T) {
	ctx := context.Background()
	snap, source := credentialSource(), credentialSource()
	ph := snap.CreateTimeEnvVars["KEY"]
	snap.CreateTimeEnvVars["NOTE"] = "cube_ph_not_a_credential"
	snap.Annotations = map[string]string{constants.CubeAnnotationCreateTimeEnvVars: "stale"}
	source.CubeNetworkConfig.Credentials = nil

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(templatecenter.GetTemplateRequest, func(context.Context, string) (*types.CreateCubeSandboxReq, error) { return snap, nil })
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) { return source, nil })
	patches.ApplyFunc(templatecenter.RegisterSnapshotRuntimeRefForCreatedSandbox, func(context.Context, string, string, string, string) error { return nil })
	patches.ApplyGlobalVar(&forkDealCubeboxCreateReqWithTemplateFn, func(_ context.Context, req *types.CreateCubeSandboxReq) error {
		applySnapshotTemplateAnnotationsAndLabels(snap, req)
		return mergeTemplateNetwork(snap, req)
	})
	var child *types.CreateCubeSandboxReq
	patches.ApplyGlobalVar(&forkCreateSandboxRunFn, func(_ context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		child = req
		return &types.CreateCubeSandboxRes{SandboxID: knownSandboxTestID, Ret: &types.Ret{RetCode: 200}}
	})
	derive := func(mode snapshotmode.Mode) {
		t.Helper()
		inputs, err := inheritedForkInputs(ctx, "src", "snap-1")
		require.NoError(t, err)
		child = nil
		_, failure := singleForkDerive(ctx, "test", "snap-1", nil, inputs, "", mode)
		require.Nil(t, failure)
		require.NotNil(t, child)
		require.Equal(t, "demo", child.CreateTimeEnvVars["KEEP"])
		require.Equal(t, "cube_ph_not_a_credential", child.CreateTimeEnvVars["NOTE"])
		require.NotContains(t, child.Annotations, constants.CubeAnnotationCreateTimeEnvVars)
		require.Equal(t, ph, snap.CreateTimeEnvVars["KEY"])
		// Verify the serialized /init input, not just the pre-merge fork inputs.
		child.Containers = []*types.Container{{
			Name: "main", Resources: &types.Resource{Cpu: "1", Mem: "1Gi"},
			Image: &types.ImageSpec{Image: "busybox:latest"},
		}}
		nodeReq, err := sandbox.ConstructCubeletReq(ctx, child)
		require.NoError(t, err)
		var env map[string]string
		require.NoError(t, json.Unmarshal([]byte(nodeReq.Annotations[constants.CubeAnnotationCreateTimeEnvVars]), &env))
		require.Equal(t, child.CreateTimeEnvVars, env)
		require.Len(t, nodeReq.GetCubeNetworkConfig().GetCredentials(), len(inputs.credentials))
		if mode.HasMemory() {
			// envd merges /init over restored state. Omission keeps the old value.
			require.Contains(t, child.CreateTimeEnvVars, "KEY")
			require.Empty(t, child.CreateTimeEnvVars["KEY"])
		} else {
			require.NotContains(t, child.CreateTimeEnvVars, "KEY")
		}
	}
	derive(snapshotmode.Full)
	require.Empty(t, child.CubeNetworkConfig.Credentials)
	derive(snapshotmode.FsOnly)
	require.Empty(t, child.CubeNetworkConfig.Credentials)

	// A snapshot taken after removal may have no record of the old binding.
	revoked := snap.CubeNetworkConfig.Credentials[0]
	snap.CubeNetworkConfig.Credentials = nil
	snap.CredentialRevocationPending = true
	_, err := inheritedForkInputs(ctx, "src", "snap-1")
	require.Error(t, err)
	snap.CredentialRevocationPending = false
	derive(snapshotmode.Full)
	require.Empty(t, child.CubeNetworkConfig.Credentials)

	// Partial revocation keeps the other binding and its live, rotated value.
	active := &api.AgentCredential{Name: "OTHER", Placeholder: "cube_ph_" + strings.Repeat("b", 64), Secret: "old", AllowedHosts: []string{"api.test"}, Header: true}
	snap.CubeNetworkConfig.Credentials = []*api.AgentCredential{revoked, active}
	snap.CreateTimeEnvVars["OTHER"] = active.Placeholder
	source.CubeNetworkConfig.Credentials = api.CloneCredentials([]*api.AgentCredential{active})
	source.CubeNetworkConfig.Credentials[0].Secret = "rotated"
	derive(snapshotmode.Full)
	require.Len(t, child.CubeNetworkConfig.Credentials, 1)
	require.Equal(t, "rotated", child.CubeNetworkConfig.Credentials[0].Secret)
	require.Equal(t, active.Placeholder, child.CreateTimeEnvVars["OTHER"])
	require.Equal(t, "old", active.Secret)

	ordinary := &types.CreateCubeSandboxReq{CreateTimeEnvVars: map[string]string{"KEY": "ordinary"}}
	applySnapshotTemplateAnnotationsAndLabels(snap, ordinary)
	require.NoError(t, mergeTemplateNetwork(snap, ordinary))
	require.Empty(t, ordinary.CubeNetworkConfig.Credentials)
	require.Equal(t, "ordinary", ordinary.CreateTimeEnvVars["KEY"])
	require.Empty(t, ordinary.CreateTimeEnvVars["OTHER"])

	// A same-named ordinary value must not be cleared on name alone.
	snap.CreateTimeEnvVars["KEY"] = "ordinary"
	inputs, err := inheritedForkInputs(ctx, "src", "snap-1")
	require.NoError(t, err)
	require.Equal(t, "ordinary", inputs.envVars["KEY"])
	snap.CreateTimeEnvVars["OTHER"] = "mismatch"
	_, err = inheritedForkInputs(ctx, "src", "snap-1")
	require.Error(t, err)
}

func TestRejectMixedCredentialsAfterMerge(t *testing.T) {
	template := credentialSource()
	template.CubeNetworkConfig.Credentials = nil
	template.CubeNetworkConfig.Rules[0].Action.Inject = []*types.EgressRuleInject{{Secret: "static-marker"}}
	req := credentialSource()
	err := mergeTemplateNetwork(template, req)
	require.ErrorContains(t, err, "static injection")
	require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), snapshotErrorCode(err))
	require.Empty(t, req.CubeNetworkConfig.Rules[0].Action.Inject)
}
