package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestDestroySandboxMissingSandboxReturnsNotFound(t *testing.T) {
	ResetAfterDestroySandboxSuccessHooks()
	defer ResetAfterDestroySandboxSuccessHooks()

	hookCalled := false
	RegisterAfterDestroySandboxSuccessHook(func(_ context.Context, _ string) error {
		hookCalled = true
		return nil
	})
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
	// Keep ID as-is so the missing-sandbox path is exercised after resolve.
	patches.ApplyFunc(ResolveSandboxID, func(_ context.Context, input string) (string, error) {
		return input, nil
	})
	patches.ApplyFunc(localcache.GetSandboxCache, func(string) *localcache.SandboxCache {
		return nil
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(sandboxspec.GetHostIP, func(context.Context, string) (string, error) {
		return "", sandboxspec.ErrSandboxSpecNotFound
	})

	got := DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{
		RequestID:    "req-missing-delete",
		SandboxID:    "sandbox-does-not-exist",
		InstanceType: cubebox.InstanceType_cubebox.String(),
		Filter: &types.CubeSandboxFilter{
			LabelSelector: map[string]string{},
		},
	})

	assert.Equal(t, int(errorcode.ErrorCode_NotFound), got.Ret.RetCode)
	assert.Equal(t, "no such sandbox", got.Ret.RetMsg)
	assert.False(t, hookCalled, "after-destroy success hook should not run for missing sandbox")
}

func TestCallCubeletDestroyLeavesTombstoneWithoutPriorCache(t *testing.T) {
	const id = "sb-sync-destroy-tombstone"
	localcache.DeleteSandboxCache(id)
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, f func(context.Context) error) error {
		return f(ctx)
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) { return nil, pausesnap.ErrNotFound })
	patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(context.Context, string, string, string, *pausesnap.Record) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(string) (*node.Node, bool) { return nil, false })
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error { return nil })
	patches.ApplyFunc(runAfterDestroySandboxSuccessHook, func(context.Context, string) error { return nil })

	err := callCubelet(context.Background(), "", "10.0.0.1:1", &cubebox.DestroyCubeSandboxRequest{SandboxID: id})
	assert.NoError(t, err)
	cached := localcache.GetSandboxCache(id)
	assert.NotNil(t, cached)
	assert.Empty(t, cached.HostIP)
	assert.Contains(t, localcache.ListKnownSandboxIDs(), id)
}

func TestDestroySandboxRouteFailureResponse(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
	patches.ApplyFunc(stampDestroyStorageBackend, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) {})
	patches.ApplyFunc(task.AddAsyncTask, func(*task.Task) error {
		t.Fatal("a failed route lookup must not enqueue destruction")
		return nil
	})
	for _, sync := range []bool{false, true} {
		for _, routeErr := range []error{
			ret.Err(errorcode.ErrorCode_CubeletUnHealthy, "sandbox route is unavailable"),
			errors.New("database unavailable"),
		} {
			p := gomonkey.ApplyFunc(dealScfSandbox, func(context.Context, *types.DeleteCubeSandboxReq, *task.Task) (bool, error) {
				return false, routeErr
			})
			rsp := DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{
				SandboxID: "abcdef0123456789abcdef0123456789", InstanceType: "cubebox", Sync: sync,
			})
			p.Reset()
			want := int(errorcode.ErrorCode_MasterInternalError)
			if status, ok := ret.FromError(routeErr); !sync && ok {
				want = int(status.Code())
				assert.Equal(t, status.Message(), rsp.Ret.RetMsg)
			} else {
				assert.Equal(t, routeErr.Error(), rsp.Ret.RetMsg)
			}
			assert.Equal(t, want, rsp.Ret.RetCode, "sync=%t err=%v", sync, routeErr)
		}
	}
}

func TestSetSyncDestroyFailurePreservesDeleteAutoResumeBusinessCodes(t *testing.T) {
	tests := []struct {
		name string
		code errorcode.ErrorCode
		msg  string
	}{
		{
			name: "capacity admission conflict",
			code: errorcode.ErrorCode_Conflict,
			msg:  "resume rejected by paused_resource_release_ratio policy: node capacity is unavailable",
		},
		{
			name: "pausing state",
			code: errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid),
			msg:  "sandbox is pausing; retry DELETE after 2 seconds",
		},
		{
			name: "unproven resume",
			code: errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskResumeFailed),
			msg:  "failed to resume paused sandbox before delete: shim timeout; retry DELETE after 5 seconds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsp := &types.DeleteCubeSandboxRes{Ret: &types.Ret{}}

			setSyncDestroyFailure(rsp, ret.Err(tt.code, tt.msg))

			assert.Equal(t, int(tt.code), rsp.Ret.RetCode)
			assert.Equal(t, tt.msg, rsp.Ret.RetMsg)
		})
	}
}

func TestSetSyncDestroyFailurePreservesTransportFailureContract(t *testing.T) {
	rsp := &types.DeleteCubeSandboxRes{Ret: &types.Ret{}}
	err := errors.New("cubelet connection reset")

	setSyncDestroyFailure(rsp, err)

	assert.Equal(t, int(errorcode.ErrorCode_MasterInternalError), rsp.Ret.RetCode)
	assert.Equal(t, "cubelet connection reset", rsp.Ret.RetMsg)
}

func TestSetSyncDestroyFailureKeepsTypedConnectionFailureInternal(t *testing.T) {
	rsp := &types.DeleteCubeSandboxRes{Ret: &types.Ret{}}
	err := ret.Err(errorcode.ErrorCode_ConnHostFailed, "cubelet connection reset")

	setSyncDestroyFailure(rsp, err)

	assert.Equal(t, int(errorcode.ErrorCode_MasterInternalError), rsp.Ret.RetCode)
	assert.Equal(t, "cubelet connection reset", rsp.Ret.RetMsg)
}

func TestStampDestroyStorageBackendFromSpec(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(sandboxspec.Get, func(_ context.Context, sandboxID string) (*types.CreateCubeSandboxReq, error) {
		assert.Equal(t, "sb-s3", sandboxID)
		return &types.CreateCubeSandboxReq{Backend: constants.SnapshotBackendS3}, nil
	})

	req := &cubebox.DestroyCubeSandboxRequest{SandboxID: "sb-s3"}
	stampDestroyStorageBackend(context.Background(), "sb-s3", req)
	assert.Equal(t, constants.SnapshotBackendS3, req.Annotations[constants.CubeAnnotationStorageBackend])
}

func TestStampDestroyStorageBackendKeepsExistingAnnotation(t *testing.T) {
	req := &cubebox.DestroyCubeSandboxRequest{
		SandboxID: "sb-s3",
		Annotations: map[string]string{
			constants.CubeAnnotationStorageBackend: constants.SnapshotBackendS3,
		},
	}
	stampDestroyStorageBackend(context.Background(), "sb-s3", req)
	assert.Equal(t, constants.SnapshotBackendS3, req.Annotations[constants.CubeAnnotationStorageBackend])
}

// TestCallCubeletReResolvesMovedRouteInsideLock covers a delete that resolved
// the origin before the lock while a concurrent move put the sandbox on
// another node; the destroy must follow the authoritative route.
func TestCallCubeletReResolvesMovedRouteInsideLock(t *testing.T) {
	const id = "sb-delete-moved"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(context.Context, string, string, string, *pausesnap.Record) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{SandboxID: id, HostID: "node-b", HostIP: "10.0.0.8"}, true
	})
	patches.ApplyFunc(localcache.GetNode, func(nodeID string) (*node.Node, bool) {
		if nodeID == "node-b" {
			return &node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		if ip == "10.0.0.8" {
			return &node.Node{InsID: "node-b", IP: ip, Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	var destroyAddr string
	patches.ApplyFunc(cubelet.Destroy, func(_ context.Context, addr string, _ *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		destroyAddr = addr
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error { return nil })
	patches.ApplyFunc(purgeDeletedSandboxRoute, func(context.Context, string, string) {})
	patches.ApplyFunc(runAfterDestroySandboxSuccessHook, func(context.Context, string) error { return nil })

	err := callCubelet(context.Background(), "node-a", "10.0.0.1:9999",
		&cubebox.DestroyCubeSandboxRequest{SandboxID: id})
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.8", destroyAddr, "the destroy must follow the proxy map, not the pre-lock endpoint")
}

// TestDestroyCrossNodeResumeRemnantDestroysTarget covers a Delete that meets a
// pause binding on the origin while the route points at the node a failed
// resume already created the sandbox on.
func TestDestroyCrossNodeResumeRemnantDestroysTarget(t *testing.T) {
	const id = "sb-resume-remnant"
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true})
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true})
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		if ip == "10.0.0.8" || ip == "10.0.0.1" {
			return &node.Node{InsID: "node-for-" + ip, IP: ip, Healthy: true}, true
		}
		return nil, false
	})
	var destroyed []string
	patches.ApplyFunc(cubelet.Destroy, func(_ context.Context, addr string, _ *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		destroyed = append(destroyed, addr)
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})
	req := &cubebox.DestroyCubeSandboxRequest{SandboxID: id}
	rec := &pausesnap.Record{SandboxID: id, NodeID: "node-a", NodeIP: "10.0.0.1"}

	require.NoError(t, pausesnap.DestroyCrossNodeRemnant(context.Background(), req, rec, "node-b", "10.0.0.8"))
	require.Equal(t, []string{"10.0.0.8"}, destroyed, "the remnant on the authoritative node must be destroyed")

	destroyed = nil
	require.NoError(t, pausesnap.DestroyCrossNodeRemnant(context.Background(), req, rec, "node-a", "10.0.0.1"))
	assert.Empty(t, destroyed, "a binding on the same node is not a remnant")
}

// TestCallCubeletKeepsRouteWhenRemnantFails: a failed remnant destroy keeps the
// route for retry.
func TestCallCubeletKeepsRouteWhenRemnantFails(t *testing.T) {
	const id = "sb-remnant-fail"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{SandboxID: id, SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "10.0.0.1"}, nil
	})
	patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(context.Context, string, string, string, *pausesnap.Record) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(pausesnap.DestroyCrossNodeRemnant, func(context.Context, *cubebox.DestroyCubeSandboxRequest, *pausesnap.Record, string, string) error {
		return errors.New("remnant failed")
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{SandboxID: id, HostID: "node-b", HostIP: "10.0.0.8"}, true
	})
	patches.ApplyFunc(localcache.GetNode, func(nodeID string) (*node.Node, bool) {
		if nodeID == "node-b" {
			return &node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		if ip == "10.0.0.8" {
			return &node.Node{InsID: "node-b", IP: ip, Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	proxyDeletes := 0
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error {
		proxyDeletes++
		return nil
	})

	err := callCubelet(context.Background(), "node-a", "10.0.0.1:9999",
		&cubebox.DestroyCubeSandboxRequest{SandboxID: id})
	require.ErrorContains(t, err, "remnant cleanup failed")
	assert.Zero(t, proxyDeletes, "a failed remnant must keep the route for retry")
}
