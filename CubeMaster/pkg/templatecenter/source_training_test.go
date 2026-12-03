// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package templatecenter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
)

func TestSourceTrainingRejectsInvalidSourceAndKindBeforeCatalog(t *testing.T) {
	for _, r := range []sourcetraining.Request{{SourceID: "../../source"}, {SourceID: "tpl-test", Kind: "snapshot"}} {
		if _, _, err := ResolveSourceTraining(context.Background(), r, true); err == nil {
			t.Fatalf("accepted %+v", r)
		}
	}
}

func TestSourceTrainingAcceptsCustomTemplateID(t *testing.T) {
	const templateID = "tpl-team-prod"
	_, id, err := NormalizeRequest(&sandboxtypes.CreateCubeSandboxReq{
		Annotations: map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: templateID},
	})
	if err != nil || id != templateID {
		t.Fatalf("normalize template ID: got %q, err %v", id, err)
	}
	setTemplateInfoCache(id, &TemplateInfo{TemplateID: id, Status: "READY",
		Replicas: []ReplicaStatus{
			{NodeIP: "192.0.2.99", Status: "FAILED"},
			{NodeIP: "192.0.2.1", Status: "READY"},
			{NodeIP: "192.0.2.2", Status: "READY"},
		}})
	t.Cleanup(func() { templateInfoCache.Delete(id) })
	got, node, err := ResolveSourceTraining(context.Background(), sourcetraining.Request{SourceID: id}, false)
	if err != nil || node != "192.0.2.1" || got.TemplateID != id || got.Kind != "template" {
		t.Fatalf("resolve training: got %+v, node %q, err %v", got, node, err)
	}
}

func TestSourceTrainingChecksStorageOnSelectedReplicaBeforeStarting(t *testing.T) {
	const source, nodeID, nodeIP = "tpl-storage-check", "node-1", "192.0.2.1"
	setTemplateInfoCache(source, &TemplateInfo{TemplateID: source, Status: "READY", Replicas: []ReplicaStatus{
		{NodeID: "node-failed", NodeIP: "192.0.2.99", Status: "FAILED"},
		{NodeID: nodeID, NodeIP: nodeIP, Status: "READY"},
		{NodeID: "node-other", NodeIP: "192.0.2.2", Status: "READY"},
	}})
	t.Cleanup(func() { templateInfoCache.Delete(source) })
	for _, test := range []struct {
		name    string
		used    uint64
		rpcErr  error
		mode    snapshotStorageMode
		wantErr string
		probes  int
	}{
		{"healthy", 30, nil, snapshotStorageModeHealthy, "", 1},
		{"warning", 70, nil, snapshotStorageModeWarn, "", 1},
		{"reject", 90, nil, snapshotStorageModeReject, "usage=90%", 1},
		{"delete only", 95, nil, snapshotStorageModeDeleteOnly, "usage=95%", 1},
		{"metrics unavailable", 0, errors.New("metrics RPC unavailable"), snapshotStorageModeUnknown, "metrics RPC unavailable", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetSnapshotStorageCachesForTest(t)
			t.Cleanup(func() { resetSnapshotStorageCachesForTest(t) })
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			calls := 0
			patches.ApplyFunc(cubelet.GetStorageMetrics, func(_ context.Context, addr string, _ *cubeboxv1.GetStorageMetricsRequest) (*cubeboxv1.GetStorageMetricsResponse, error) {
				calls++
				require.Equal(t, nodeIP, addr)
				if test.rpcErr != nil {
					return nil, test.rpcErr
				}
				metrics := healthyMetrics()
				metrics["total_bytes"], metrics["used_bytes"] = 100, test.used
				return &cubeboxv1.GetStorageMetricsResponse{Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success}, NodeId: nodeID, Metrics: metrics}, nil
			})
			ctx, req := context.Background(), sourcetraining.Request{SourceID: source}
			_, addr, err := ResolveSourceTraining(ctx, req, false)
			require.NoError(t, err)
			require.Equal(t, nodeIP, addr)
			require.Zero(t, calls)
			for i := 0; i < 2; i++ {
				_, addr, err = ResolveSourceTraining(ctx, req, true)
				if test.wantErr == "" {
					require.NoError(t, err)
					require.Equal(t, nodeIP, addr)
				} else {
					require.ErrorContains(t, err, test.wantErr)
					require.ErrorContains(t, err, nodeID)
					require.Empty(t, addr)
				}
				state, ok := localcache.GetSnapshotStorageState(nodeID, nodeIP)
				require.True(t, ok)
				require.Equal(t, string(test.mode), state.Mode)
				_, ok = localcache.GetSnapshotStorageState("node-other", "192.0.2.2")
				require.False(t, ok)
			}
			require.Equal(t, test.probes, calls)
		})
	}
}

func TestBuildSnapshotRequestsRetainsTrainingOrigin(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{RequestID: "req-test"}, Annotations: map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: "tpl-origin"}}
	created, stored, err := buildSnapshotRequests(req, "snap-new", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []*sandboxtypes.CreateCubeSandboxReq{created, stored} {
		if value.Annotations[sourcetraining.OriginTemplateAnnotation] != "tpl-origin" {
			t.Fatal("lost training provenance")
		}
		if value.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "snap-new" {
			t.Fatal("restore source changed")
		}
	}
	if req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "tpl-origin" {
		t.Fatal("mutated origin")
	}
}

func TestSourceTrainingChecksStorageOnSnapshotOrigin(t *testing.T) {
	const id, nodeID, ip = "snap-storage-check", "origin-node", "192.0.2.20"
	resetSnapshotStorageCachesForTest(t)
	t.Cleanup(func() { resetSnapshotStorageCachesForTest(t) })
	cacheSnapshotStorageState(nodeID, ip, snapshotStorageState{NodeID: nodeID, NodeIP: ip, Mode: snapshotStorageModeReject, UsagePct: 91, LastUpdatedAt: time.Now()})
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(GetSnapshotInfo, func(_ context.Context, requested string, includeRequest bool) (*SnapshotInfo, error) {
		require.Equal(t, id, requested)
		require.True(t, includeRequest)
		return &SnapshotInfo{Status: "READY", OriginNodeID: nodeID, OriginNodeIP: ip, Replicas: []ReplicaStatus{{NodeID: "other", NodeIP: "192.0.2.50", Status: "READY"}}, CreateRequest: &sandboxtypes.CreateCubeSandboxReq{Annotations: map[string]string{sourcetraining.OriginTemplateAnnotation: "tpl-origin"}}}, nil
	})
	req := sourcetraining.Request{SourceID: id}
	resolved, addr, err := ResolveSourceTraining(context.Background(), req, false)
	require.NoError(t, err)
	require.Equal(t, ip, addr)
	require.Equal(t, "tpl-origin", resolved.TemplateID)
	_, addr, err = ResolveSourceTraining(context.Background(), req, true)
	require.Empty(t, addr)
	require.ErrorContains(t, err, nodeID)
	require.ErrorContains(t, err, "usage=91%")
}
