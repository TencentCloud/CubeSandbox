// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSandboxInfoRollbackPendingPreservesRouteAndPauseView(t *testing.T) {
	for _, name := range []string{"with-binding", "without-binding", "different-host"} {
		t.Run(name, func(t *testing.T) {
			const id = "sb-info-cleanup"
			localcache.SetSandboxCache(id, &localcache.SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
			t.Cleanup(func() { localcache.DeleteSandboxCache(id) })
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) { return nil, false })
			p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				if name == "without-binding" {
					return nil, pausesnap.ErrNotFound
				}
				rec := readyInfoRecord(id)
				if name == "different-host" {
					rec.NodeID, rec.NodeIP = "node-b", "10.0.0.2"
				}
				return rec, nil
			})
			p.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) { return &node.Node{IP: ip, InsID: "node-a", Healthy: true}, true })
			p.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip + ":50051" })
			p.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) { return specWithIdentity(), nil })
			st, err := status.New(codes.Unavailable, "resume rollback pending").WithDetails(&cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_ResumeRollbackPending, RetMsg: "resume rollback pending"})
			require.NoError(t, err)
			p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				return nil, st.Err()
			})
			ctx := CubeLog.WithRequestTrace(t.Context(), &CubeLog.RequestTrace{RequestID: "info-cleanup"})
			rsp := SandboxInfo(ctx, &types.GetCubeSandboxReq{RequestID: "info-cleanup", SandboxID: id})
			if name == "with-binding" {
				require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
				require.Len(t, rsp.Data, 1)
				require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
			} else {
				require.Equal(t, int(cubeleterrorcode.ErrorCode_ResumeRollbackPending), rsp.Ret.RetCode)
			}
			require.NotNil(t, localcache.GetSandboxCache(id), "pending cleanup must not expire a valid route")
		})
	}
}

func TestApplyPauseBindingToInfoIncludesLifecycleEndAt(t *testing.T) {
	const sandboxID = "sb-paused-info"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(_ context.Context, gotSandboxID string) (*basetypes.SandboxProxyMap, bool) {
		require.Equal(t, sandboxID, gotSandboxID)
		return &basetypes.SandboxProxyMap{
			SandboxID: sandboxID,
			HostIP:    "10.0.0.1",
			SandboxIP: "192.168.0.2",
		}, true
	})
	rec := &pausesnap.Record{
		SandboxID:  sandboxID,
		SnapshotID: "snap-paused-info",
		Status:     pausesnap.StatusReady,
		NodeIP:     "10.0.0.1",
	}

	for _, tc := range []struct {
		name         string
		endAt        int64
		cubeletEndAt int64
		wantLookups  int
	}{
		{name: "finite timeout", endAt: 123456789, wantLookups: 1},
		{name: "never timeout", endAt: 0, wantLookups: 1},
		{name: "live metadata wins over the node snapshot", endAt: 123456789, cubeletEndAt: 987654321},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &mockTimeoutProvider{returnEndAt: tc.endAt}
			previousProvider := getTimeoutProvider()
			SetTimeoutProvider(provider)
			t.Cleanup(func() { SetTimeoutProvider(previousProvider) })

			rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
			if tc.cubeletEndAt != 0 {
				rsp.Data = []*types.SandboxData{{SandboxID: sandboxID, EndAt: tc.cubeletEndAt}}
			}
			filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{
				SandboxID: sandboxID,
			}, rsp, rec, rec.NodeIP)

			require.True(t, filled)
			require.Len(t, rsp.Data, 1)
			// The live metadata read is authoritative, matching the list path
			// (TestEnrichSandboxListEndAtsAppliesAuthoritativeZero); a stale
			// node snapshot is replaced by it.
			require.Equal(t, tc.endAt, rsp.Data[0].EndAt)
			require.Equal(t, tc.wantLookups, provider.lookupCalls)
		})
	}
}

func readyInfoRecord(sandboxID string) *pausesnap.Record {
	return &pausesnap.Record{
		SandboxID:  sandboxID,
		SnapshotID: "snap-info",
		Status:     pausesnap.StatusReady,
		NodeID:     "node-a",
		NodeIP:     "10.0.0.1",
	}
}

func patchInfoProxy(t *testing.T, sandboxID string) *gomonkey.Patches {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(_ context.Context, got string) (*basetypes.SandboxProxyMap, bool) {
		if got != sandboxID {
			return nil, false
		}
		return &basetypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: "10.0.0.9", SandboxIP: "192.168.0.9"}, true
	})
	return patches
}

func TestApplyPauseBindingToInfoKeepsTombstoneIdentity(t *testing.T) {
	const sandboxID = "sb-tombstone"
	patchInfoProxy(t, sandboxID)
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}, Data: []*types.SandboxData{{
		SandboxID:  sandboxID,
		Status:     int32(cubebox.ContainerState_CONTAINER_PAUSED),
		Labels:     map[string]string{"app": "demo"},
		TemplateID: "tpl-1",
		NameSpace:  "ns-a",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: "tpl-1",
		},
		Containers: []*types.ContainerInfo{{
			ContainerID: sandboxID,
			Status:      int32(cubebox.ContainerState_CONTAINER_PAUSED),
			Cpu:         "1",
			Type:        "sandbox",
		}},
	}}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, readyInfoRecord(sandboxID), "10.0.0.1")
	require.True(t, filled)
	got := rsp.Data[0]
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), got.Status)
	require.Equal(t, "demo", got.Labels["app"])
	require.Equal(t, "tpl-1", got.TemplateID)
	require.Equal(t, "ns-a", got.NameSpace)
	require.Equal(t, "1", got.Containers[0].Cpu)
	require.Equal(t, "snap-info", got.Annotations[constants.CubeAnnotationPauseSnapshotID])
	require.Equal(t, "tpl-1", got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	require.Equal(t, "10.0.0.1", got.HostIP)
	require.Empty(t, got.SandboxIP)
}

func TestApplyPauseBindingToInfoStaleReadyReportsRunning(t *testing.T) {
	const sandboxID = "sb-stale"
	patches := patchInfoProxy(t, sandboxID)
	var deleted int
	patches.ApplyFunc(pausesnap.Delete, func(context.Context, string) error {
		deleted++
		return nil
	})
	before := pauseStaleCount("info")
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}, Data: []*types.SandboxData{{
		SandboxID: sandboxID,
		Status:    int32(cubebox.ContainerState_CONTAINER_RUNNING),
		Labels:    map[string]string{"app": "live"},
	}}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, readyInfoRecord(sandboxID), "10.0.0.1")
	require.False(t, filled)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_RUNNING), rsp.Data[0].Status)
	require.Equal(t, "live", rsp.Data[0].Labels["app"])
	require.Equal(t, before+1, pauseStaleCount("info"))
	require.Zero(t, deleted)
}

func TestApplyPauseBindingToInfoReadyWithoutNodeRecordUsesSpec(t *testing.T) {
	const sandboxID = "sb-spec"
	patches := patchInfoProxy(t, sandboxID)
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return specWithIdentity(), nil
	})
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, readyInfoRecord(sandboxID), "10.0.0.1")
	require.True(t, filled)
	got := rsp.Data[0]
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), got.Status)
	require.Equal(t, "demo", got.Labels["app"])
	require.Equal(t, "tpl-1", got.TemplateID)
	require.Equal(t, "/data", got.VolumeMounts[0].ContainerPath)
	require.Zero(t, got.Containers[0].CreateAt)
}

func TestApplyPauseBindingToInfoReadyWithoutSpecIsMinimal(t *testing.T) {
	const sandboxID = "sb-nospec"
	patches := patchInfoProxy(t, sandboxID)
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return nil, sandboxspec.ErrSandboxSpecNotFound
	})
	before := pauseViewWithoutSpecCount("info")
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, readyInfoRecord(sandboxID), "10.0.0.1")
	require.True(t, filled)
	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Equal(t, sandboxID, rsp.Data[0].SandboxID)
	require.Empty(t, rsp.Data[0].Labels)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
	require.Equal(t, before+1, pauseViewWithoutSpecCount("info"))
}

func TestApplyPauseBindingToInfoCreatingOverRunningKeepsIdentity(t *testing.T) {
	const sandboxID = "sb-creating"
	patchInfoProxy(t, sandboxID)
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}, Data: []*types.SandboxData{{
		SandboxID: sandboxID,
		Status:    int32(cubebox.ContainerState_CONTAINER_RUNNING),
		Labels:    map[string]string{"app": "demo"},
		Containers: []*types.ContainerInfo{{
			ContainerID: sandboxID,
			Status:      int32(cubebox.ContainerState_CONTAINER_RUNNING),
		}},
	}}}
	rec := readyInfoRecord(sandboxID)
	rec.Status = pausesnap.StatusCreating
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, rec, rec.NodeIP)
	require.True(t, filled)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSING), rsp.Data[0].Status)
	require.Equal(t, "demo", rsp.Data[0].Labels["app"])
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSING), rsp.Data[0].Containers[0].Status)
}

func TestApplyPauseBindingToInfoCreatingOverPausedKeepsNodeView(t *testing.T) {
	const sandboxID = "sb-creating-paused"
	patchInfoProxy(t, sandboxID)
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}, Data: []*types.SandboxData{{
		SandboxID: sandboxID,
		Status:    int32(cubebox.ContainerState_CONTAINER_PAUSED),
		Labels:    map[string]string{"app": "demo"},
	}}}
	rec := readyInfoRecord(sandboxID)
	rec.Status = pausesnap.StatusCreating
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, rec, rec.NodeIP)
	require.False(t, filled)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
	require.Equal(t, "snap-info", rsp.Data[0].Annotations[constants.CubeAnnotationPauseSnapshotID])
	require.Equal(t, "demo", rsp.Data[0].Labels["app"])
}

func TestApplyPauseBindingToInfoFailedOverUnknownKeepsIdentity(t *testing.T) {
	const sandboxID = "sb-failed"
	patchInfoProxy(t, sandboxID)
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}, Data: []*types.SandboxData{{
		SandboxID: sandboxID,
		Status:    int32(cubebox.ContainerState_CONTAINER_UNKNOWN),
		Labels:    map[string]string{"app": "demo"},
		Containers: []*types.ContainerInfo{{
			ContainerID: sandboxID,
			Status:      int32(cubebox.ContainerState_CONTAINER_UNKNOWN),
		}},
	}}}
	rec := readyInfoRecord(sandboxID)
	rec.Status = pausesnap.StatusFailed
	rec.LastError = "freeze failed"
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, rec, rec.NodeIP)
	require.True(t, filled)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_UNKNOWN), rsp.Data[0].Status)
	require.Equal(t, "demo", rsp.Data[0].Labels["app"])
	require.Equal(t, "freeze failed", rsp.Data[0].Annotations[constants.CubeAnnotationPauseError])
}

func TestApplyPauseBindingToInfoDeleteFailedWithoutNodeRecordIsPaused(t *testing.T) {
	const sandboxID = "sb-delete-failed"
	patchInfoProxy(t, sandboxID)
	rec := readyInfoRecord(sandboxID)
	rec.Status = pausesnap.StatusDeleteFailed
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, rec, rec.NodeIP)
	require.True(t, filled)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
}

func TestApplyPauseBindingToInfoPinnedWrongHostDoesNotSynthesize(t *testing.T) {
	const sandboxID = "sb-wrong-host"
	rec := readyInfoRecord(sandboxID)
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{
		SandboxID: sandboxID,
		HostID:    "node-other",
	}, rsp, rec, "10.9.9.9")
	require.False(t, filled)
	require.Empty(t, rsp.Data)
}

func TestApplyPauseBindingToInfoPinnedMatchingHostSynthesizes(t *testing.T) {
	const sandboxID = "sb-right-host"
	patchInfoProxy(t, sandboxID)
	rec := readyInfoRecord(sandboxID)
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{
		SandboxID: sandboxID,
		HostID:    rec.NodeID,
	}, rsp, rec, rec.NodeIP)
	require.True(t, filled)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
	require.Equal(t, rec.NodeID, rsp.Data[0].HostID)
}

func TestApplyPauseBindingToInfoDoesNotRequireProxyMap(t *testing.T) {
	const sandboxID = "sb-noproxy"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return nil, false
	})
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, rsp, readyInfoRecord(sandboxID), "10.0.0.1")
	require.True(t, filled)
	require.Equal(t, "10.0.0.1", rsp.Data[0].HostIP)
	require.Equal(t, "node-a", rsp.Data[0].HostID)
}

func TestInfoResumeClaimIsRetryableBeforeHostLookup(t *testing.T) {
	deps := sandboxInfoLookupDeps{
		getPauseBinding: func(context.Context, string) (*pausesnap.Record, error) {
			return &pausesnap.Record{SandboxID: "sb", SnapshotID: "snap-original", Status: pausesnap.StatusResuming, LastError: "private dispatch identity"}, nil
		},
	}
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	ep, _, _, _, ok := checkValidAndGetReqWithDeps(t.Context(), &types.GetCubeSandboxReq{SandboxID: "sb"}, &cubebox.ListCubeSandboxRequest{}, rsp, deps)
	require.False(t, ok)
	require.Empty(t, ep)
	require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), rsp.Ret.RetCode)
	require.NotContains(t, rsp.Ret.RetMsg, "private")
}

func TestCheckValidAndGetReqFallsBackToPauseBinding(t *testing.T) {
	const sandboxID = "sb-locate"
	deps := sandboxInfoLookupDeps{
		getPauseBinding: func(context.Context, string) (*pausesnap.Record, error) {
			return readyInfoRecord(sandboxID), nil
		},
		getSandboxProxyMap: func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
			return nil, false
		},
		getNode: func(string) (*node.Node, bool) {
			return nil, false
		},
		getNodesByIP: func(ip string) (*node.Node, bool) {
			return &node.Node{IP: ip, InsID: "node-a", Healthy: true}, true
		},
		getCubeletAddr: func(hostIP string) string { return hostIP + ":50051" },
	}

	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	endpoint, locatedHost, rec, _, ok := checkValidAndGetReqWithDeps(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, &cubebox.ListCubeSandboxRequest{}, rsp, deps)
	require.True(t, ok)
	require.Equal(t, "10.0.0.1:50051", endpoint)
	require.Equal(t, "10.0.0.1", locatedHost)
	require.Equal(t, sandboxID, rec.SandboxID)
}

func TestCheckValidAndGetReqUsesInjectedHostLookup(t *testing.T) {
	const hostID = "node-a"
	called := false
	deps := sandboxInfoLookupDeps{
		getPauseBinding: func(context.Context, string) (*pausesnap.Record, error) {
			return nil, pausesnap.ErrNotReady
		},
		getSandboxProxyMap: func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
			return nil, false
		},
		getNode: func(got string) (*node.Node, bool) {
			called = true
			require.Equal(t, hostID, got)
			return &node.Node{IP: "10.0.0.1", Healthy: true}, true
		},
		getNodesByIP: func(string) (*node.Node, bool) {
			t.Fatal("host lookup must not use the IP index")
			return nil, false
		},
		getCubeletAddr: func(hostIP string) string { return hostIP + ":50051" },
	}

	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	endpoint, locatedHost, _, _, ok := checkValidAndGetReqWithDeps(context.Background(), &types.GetCubeSandboxReq{HostID: hostID}, &cubebox.ListCubeSandboxRequest{}, rsp, deps)
	require.True(t, ok)
	require.True(t, called)
	require.Equal(t, "10.0.0.1:50051", endpoint)
	require.Equal(t, "10.0.0.1", locatedHost)
}

func TestCheckValidAndGetReqRejectsNilHostNode(t *testing.T) {
	deps := sandboxInfoLookupDeps{
		getNode: func(string) (*node.Node, bool) { return nil, true },
	}
	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	_, _, _, _, ok := checkValidAndGetReqWithDeps(context.Background(), &types.GetCubeSandboxReq{HostID: "node-a"}, &cubebox.ListCubeSandboxRequest{}, rsp, deps)
	require.False(t, ok)
	require.Equal(t, int(errorcode.ErrorCode_NotFound), rsp.Ret.RetCode)
}

func TestCheckValidAndGetReqPrefersCacheOverBinding(t *testing.T) {
	const sandboxID = "sb-cache-wins"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.2.0.2"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		rec := readyInfoRecord(sandboxID)
		rec.NodeIP = "10.1.0.1"
		return rec, nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, InsID: "node", Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })

	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	endpoint, locatedHost, _, _, ok := checkValidAndGetReq(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, &cubebox.ListCubeSandboxRequest{}, rsp)
	require.True(t, ok)
	require.Equal(t, "10.2.0.2:50051", endpoint)
	require.Equal(t, "10.2.0.2", locatedHost)
}

func TestCheckValidAndGetReqServesShimlessPauseWhenNodeUnhealthy(t *testing.T) {
	const sandboxID = "sb-unhealthy-bind"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{HostIP: "10.0.0.1"}, true
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return readyInfoRecord(sandboxID), nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, Healthy: false}, true
	})

	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	endpoint, locatedHost, rec, _, ok := checkValidAndGetReq(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, &cubebox.ListCubeSandboxRequest{}, rsp)
	require.True(t, ok)
	require.Empty(t, endpoint)
	require.Equal(t, "10.0.0.1", locatedHost)
	require.NotNil(t, rec)
}

func TestCheckValidAndGetReqKeepsUnhealthyErrorOtherwise(t *testing.T) {
	const sandboxID = "sb-unhealthy-live"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{HostIP: "10.0.0.1"}, true
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		rec := readyInfoRecord(sandboxID)
		rec.Status = pausesnap.StatusCreating
		return rec, nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, Healthy: false}, true
	})

	rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	_, _, _, _, ok := checkValidAndGetReq(context.Background(), &types.GetCubeSandboxReq{SandboxID: sandboxID}, &cubebox.ListCubeSandboxRequest{}, rsp)
	require.False(t, ok)
	require.Equal(t, int(errorcode.ErrorCode_CubeletUnHealthy), rsp.Ret.RetCode)

	rsp = &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	patches.ApplyFunc(localcache.GetNode, func(string) (*node.Node, bool) {
		return &node.Node{IP: "10.0.0.1", Healthy: false}, true
	})
	_, _, _, _, ok = checkValidAndGetReq(context.Background(), &types.GetCubeSandboxReq{
		SandboxID: sandboxID,
		HostID:    "node-a",
	}, &cubebox.ListCubeSandboxRequest{}, rsp)
	require.False(t, ok)
	require.Equal(t, int(errorcode.ErrorCode_CubeletUnHealthy), rsp.Ret.RetCode)
}

func TestSandboxInfoUnhealthyNodeServesSpecView(t *testing.T) {
	const sandboxID = "sb-info-unhealthy"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.0.0.1"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	var listed int
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxIP: "192.168.0.8"}, true
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return readyInfoRecord(sandboxID), nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(string) (*node.Node, bool) {
		return &node.Node{IP: "10.0.0.1", InsID: "node-a", Healthy: false}, true
	})
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return specWithIdentity(), nil
	})
	patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		listed++
		return nil, errors.New("should not be called")
	})

	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "req-unhealthy"})
	rsp := SandboxInfo(ctx, &types.GetCubeSandboxReq{RequestID: "req-unhealthy", SandboxID: sandboxID})
	require.Zero(t, listed)
	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
	require.Equal(t, "demo", rsp.Data[0].Labels["app"])
	require.Equal(t, "192.168.0.8", rsp.Data[0].SandboxIP)
}

func TestSandboxInfoUnhealthyOtherNodeDoesNotSynthesize(t *testing.T) {
	const sandboxID = "sb-info-unhealthy-other"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.0.0.8"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	var listed int
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{HostIP: "10.0.0.8"}, true
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return readyInfoRecord(sandboxID), nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, InsID: "node-b", Healthy: false}, true
	})
	patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		listed++
		return nil, errors.New("should not be called")
	})

	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "req-unhealthy-other"})
	rsp := SandboxInfo(ctx, &types.GetCubeSandboxReq{RequestID: "req-unhealthy-other", SandboxID: sandboxID})
	require.Zero(t, listed)
	require.Equal(t, int(errorcode.ErrorCode_CubeletUnHealthy), rsp.Ret.RetCode)
}

func TestSandboxInfoCubeletErrorStillFails(t *testing.T) {
	const sandboxID = "sb-info-rpc"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.0.0.3"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{HostIP: "10.0.0.3"}, true
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return readyInfoRecord(sandboxID), nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, InsID: "node", Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
	patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return nil, errors.New("cubelet down")
	})

	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "req-rpc"})
	rsp := SandboxInfo(ctx, &types.GetCubeSandboxReq{RequestID: "req-rpc", SandboxID: sandboxID})
	require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)
}

func TestApplyPauseBindingToInfoUnpinnedOtherHostDoesNotSynthesize(t *testing.T) {
	const sandboxID = "sb-other-host"
	for _, status := range []string{pausesnap.StatusReady, pausesnap.StatusCreating, pausesnap.StatusFailed} {
		t.Run(status, func(t *testing.T) {
			rec := readyInfoRecord(sandboxID)
			rec.Status = status
			rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
			filled := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{
				SandboxID: sandboxID,
			}, rsp, rec, "10.0.0.8")
			require.False(t, filled)
			require.Empty(t, rsp.Data)
		})
	}
}

func TestSandboxInfoHealthyEmptyListOnBindingNodeSynthesizes(t *testing.T) {
	const sandboxID = "sb-info-empty-bind"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.0.0.1"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	var listed int
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return readyInfoRecord(sandboxID), nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, InsID: "node-a", Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return specWithIdentity(), nil
	})
	patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		listed++
		return &cubebox.ListCubeSandboxResponse{}, nil
	})

	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "req-empty-bind"})
	rsp := SandboxInfo(ctx, &types.GetCubeSandboxReq{RequestID: "req-empty-bind", SandboxID: sandboxID})
	require.Equal(t, 1, listed)
	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Equal(t, int32(cubebox.ContainerState_CONTAINER_PAUSED), rsp.Data[0].Status)
	require.Equal(t, "demo", rsp.Data[0].Labels["app"])
	require.Equal(t, "10.0.0.1", rsp.Data[0].HostIP)
}

func TestSandboxInfoHealthyEmptyListOnOtherNodeDoesNotSynthesize(t *testing.T) {
	const sandboxID = "sb-info-empty-other"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.0.0.8"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	var listed int
	var specs int
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{HostIP: "10.0.0.8", SandboxIP: "192.168.0.8"}, true
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return readyInfoRecord(sandboxID), nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{IP: ip, InsID: "node-b", Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		specs++
		return specWithIdentity(), nil
	})
	patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		listed++
		return &cubebox.ListCubeSandboxResponse{}, nil
	})

	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "req-empty-other"})
	rsp := SandboxInfo(ctx, &types.GetCubeSandboxReq{RequestID: "req-empty-other", SandboxID: sandboxID})
	require.Equal(t, 1, listed)
	require.Zero(t, specs)
	require.Equal(t, int(errorcode.ErrorCode_NotFoundAtCubelet), rsp.Ret.RetCode)
	require.Empty(t, rsp.Data)
}

func TestSandboxInfoPauseBindingLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lookupErr error
		nodeRow   bool
		noHost    bool
		want      errorcode.ErrorCode
	}{
		{"empty node and failed lookup", errors.New("database unavailable"), false, false, errorcode.ErrorCode_DBError},
		{"lookup timeout", context.DeadlineExceeded, false, false, errorcode.ErrorCode_DBError},
		{"no host and failed lookup", errors.New("database unavailable"), false, true, errorcode.ErrorCode_DBError},
		{"node row survives failed lookup", errors.New("database unavailable"), true, false, errorcode.ErrorCode_Success},
		{"binding not found", pausesnap.ErrNotFound, false, false, errorcode.ErrorCode_NotFoundAtCubelet},
		{"pause store unconfigured", pausesnap.ErrNotReady, false, false, errorcode.ErrorCode_NotFoundAtCubelet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const sandboxID = "sb-info-binding-failure"
			// Route lookup now caches successful proxy reads. Isolate each
			// observation so the missing-host case cannot inherit a prior host.
			localcache.DeleteSandboxCache(sandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
			var lookups int
			deps := sandboxInfoLookupDeps{
				getPauseBinding: func(context.Context, string) (*pausesnap.Record, error) {
					lookups++
					return nil, tc.lookupErr
				},
				getSandboxProxyMap: func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
					if tc.noHost {
						return nil, false
					}
					return &basetypes.SandboxProxyMap{HostIP: "10.0.0.1"}, true
				},
				getNodesByIP: func(ip string) (*node.Node, bool) {
					return &node.Node{IP: ip, Healthy: true}, true
				},
				getCubeletAddr: func(host string) string { return host + ":50051" },
			}
			rsp := &types.GetCubeSandboxRes{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
			req := &types.GetCubeSandboxReq{SandboxID: sandboxID}
			endpoint, _, _, bindingErr, ok := checkValidAndGetReqWithDeps(t.Context(), req, &cubebox.ListCubeSandboxRequest{}, rsp, deps)
			require.Equal(t, 1, lookups)
			if tc.noHost {
				require.False(t, ok)
				require.Empty(t, endpoint)
			} else {
				require.True(t, ok)
				require.NotEmpty(t, endpoint)
				// Model the node observation after lookup. A pending resume
				// yields no row; an ordinary observed sandbox remains usable.
				if tc.nodeRow {
					rsp.Data = []*types.SandboxData{{SandboxID: sandboxID}}
				}
				require.Equal(t, tc.nodeRow, checkSandboxInfoFound(rsp, bindingErr))
			}
			require.Equal(t, int(tc.want), rsp.Ret.RetCode)
		})
	}
}

func TestApplyPauseBindingToInfoPopulatesRemoteStatus(t *testing.T) {
	rec := &pausesnap.Record{
		SandboxID:    "sb-pause-remote",
		SnapshotID:   "snap-pause-1",
		Status:       pausesnap.StatusReady,
		NodeID:       "node-a",
		NodeIP:       "10.0.0.1",
		Backend:      "cubestor",
		RemoteStatus: "ready",
	}
	rsp := &types.GetCubeSandboxRes{
		Ret: &types.Ret{},
		Data: []*types.SandboxData{
			{
				SandboxID: "sb-pause-remote",
				Status:    int32(cubebox.ContainerState_CONTAINER_PAUSED),
			},
		},
	}
	ok := applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: "sb-pause-remote"}, rsp, rec, "10.0.0.1")
	require.True(t, ok)
	require.Len(t, rsp.Data, 1)
	require.Equal(t, "cubestor", rsp.Data[0].Backend)
	require.Equal(t, "snap-pause-1", rsp.Data[0].PauseSnapshotID)
	require.Equal(t, "ready", rsp.Data[0].RemoteStatus)

	// Stale READY binding on a running sandbox must not stamp pause metadata.
	running := &types.GetCubeSandboxRes{
		Ret: &types.Ret{},
		Data: []*types.SandboxData{
			{
				SandboxID: "sb-pause-remote",
				Status:    int32(cubebox.ContainerState_CONTAINER_RUNNING),
			},
		},
	}
	ok = applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: "sb-pause-remote"}, running, rec, "10.0.0.1")
	require.False(t, ok)
	require.Empty(t, running.Data[0].PauseSnapshotID)
	require.Empty(t, running.Data[0].RemoteStatus)

	// FAILED binding on a PAUSED node must map stale "pending" remote_status to "failed".
	failedRec := &pausesnap.Record{
		SandboxID:    "sb-pause-failed",
		SnapshotID:   "snap-pause-fail",
		Status:       pausesnap.StatusFailed,
		NodeID:       "node-a",
		NodeIP:       "10.0.0.1",
		Backend:      "cubestor",
		RemoteStatus: "pending",
	}
	failedPaused := &types.GetCubeSandboxRes{
		Ret: &types.Ret{},
		Data: []*types.SandboxData{
			{
				SandboxID: "sb-pause-failed",
				Status:    int32(cubebox.ContainerState_CONTAINER_PAUSED),
			},
		},
	}
	ok = applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: "sb-pause-failed"}, failedPaused, failedRec, "10.0.0.1")
	require.False(t, ok)
	require.Equal(t, "failed", failedPaused.Data[0].RemoteStatus)

	// Non-pausing/paused status (e.g. EXITED) with non-overriding binding must not stamp pause metadata.
	unknownRec := &pausesnap.Record{
		SandboxID:    "sb-exited",
		SnapshotID:   "snap-exited",
		Status:       "UNKNOWN_STATUS",
		Backend:      "cubestor",
		RemoteStatus: "pending",
	}
	exited := &types.GetCubeSandboxRes{
		Ret: &types.Ret{},
		Data: []*types.SandboxData{
			{
				SandboxID: "sb-exited",
				Status:    int32(cubebox.ContainerState_CONTAINER_EXITED),
			},
		},
	}
	ok = applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: "sb-exited"}, exited, unknownRec, "10.0.0.1")
	require.False(t, ok)
	require.Empty(t, exited.Data[0].PauseSnapshotID)
	require.Empty(t, exited.Data[0].RemoteStatus)
}

func TestApplySandboxConfigPopulatesBackend(t *testing.T) {
	items := []*types.SandboxData{
		{
			SandboxID:   "sb-anno",
			Status:      int32(cubebox.ContainerState_CONTAINER_RUNNING),
			Annotations: map[string]string{constants.CubeAnnotationStorageBackend: "jfs"},
		},
		{
			SandboxID: "sb-spec",
			Status:    int32(cubebox.ContainerState_CONTAINER_RUNNING),
		},
	}
	specs := map[string]*types.CreateCubeSandboxReq{
		"sb-spec": {Backend: "cubestor"},
	}
	applySandboxConfig(items, specs, nil)
	require.Equal(t, "jfs", items[0].Backend)
	require.Equal(t, "cubestor", items[1].Backend)
}

func TestPauseBindingRemoteStatusConsistentAcrossInfoAndList(t *testing.T) {
	cases := []struct {
		name string
		rec  *pausesnap.Record
		want string
	}{
		{
			name: "failed shared binding maps pending to failed",
			rec: &pausesnap.Record{
				SandboxID:    "sb-failed-shared",
				SnapshotID:   "snap-failed-shared",
				Status:       pausesnap.StatusFailed,
				NodeID:       "node-a",
				NodeIP:       "10.0.0.1",
				Backend:      "cubestor",
				RemoteStatus: "pending",
			},
			want: constants.RemoteStatusFailed,
		},
		{
			name: "failed xfs binding stays empty",
			rec: &pausesnap.Record{
				SandboxID:  "sb-failed-xfs",
				SnapshotID: "snap-failed-xfs",
				Status:     pausesnap.StatusFailed,
				NodeID:     "node-a",
				NodeIP:     "10.0.0.1",
				Backend:    "xfs",
			},
			want: "",
		},
		{
			name: "ready shared binding keeps ready",
			rec: &pausesnap.Record{
				SandboxID:    "sb-ready-shared",
				SnapshotID:   "snap-ready-shared",
				Status:       pausesnap.StatusReady,
				NodeID:       "node-a",
				NodeIP:       "10.0.0.1",
				Backend:      "cubestor",
				RemoteStatus: constants.RemoteStatusReady,
			},
			want: constants.RemoteStatusReady,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			infoRsp := &types.GetCubeSandboxRes{
				Ret: &types.Ret{},
				Data: []*types.SandboxData{
					{
						SandboxID: tc.rec.SandboxID,
						Status:    int32(cubebox.ContainerState_CONTAINER_PAUSED),
					},
				},
			}
			applyPauseBindingToInfo(context.Background(), &types.GetCubeSandboxReq{SandboxID: tc.rec.SandboxID}, infoRsp, tc.rec, tc.rec.NodeIP)

			listItems := applyPauseBindings(
				context.Background(),
				[]*types.SandboxBriefData{
					{
						SandboxID: tc.rec.SandboxID,
						Status:    int32(cubebox.ContainerState_CONTAINER_PAUSED),
					},
				},
				[]*pausesnap.Record{tc.rec},
				pauseBindingMerge{},
			)
			synthRow := pauseBindingRow(tc.rec)

			require.Equal(t, tc.want, infoRsp.Data[0].RemoteStatus)
			require.Equal(t, tc.want, listItems[0].RemoteStatus)
			require.Equal(t, tc.want, synthRow.RemoteStatus)
		})
	}
}
