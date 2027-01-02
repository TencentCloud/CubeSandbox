// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	dbmodels "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type connectTimeoutProvider struct {
	mockTimeoutProvider
	policy IdlePolicy
	held   func(context.Context)
}

func (p *connectTimeoutProvider) LookupIdlePolicies(ctx context.Context, _ []string) (map[string]IdlePolicy, error) {
	p.held(ctx)
	return map[string]IdlePolicy{p.policy.SandboxID: p.policy}, nil
}

func (p *connectTimeoutProvider) RefreshTimeout(ctx context.Context, id string, seconds int) (int64, error) {
	p.held(ctx)
	return p.mockTimeoutProvider.RefreshTimeout(ctx, id, seconds)
}

func TestConnectMinimumUsesNodeRemaining(t *testing.T) {
	const id = "sb-connect"
	r := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("connect", &config.RedisConf{Nodes: r.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patch := gomonkey.ApplyFuncReturn(wrapredis.GetRedis, pool)
	t.Cleanup(patch.Reset)
	seedCache(t, id, "127.0.0.1")
	r.HSet(rediskey.SandboxProxy(id), "HostID", "node", "SandboxIP", "192.0.2.1")
	r.HSet(rediskey.NodeEndpoint(), "node", "127.0.0.1")
	for _, tc := range []struct {
		name         string
		stored, want int
		change       bool
		window       int
	}{
		{"shorter request keeps stored window", 600, 30, true, 600},
		{"larger request extends window", 30, 600, true, 600},
		{"stored never stays unchanged", -1, 30, false, 0},
		{"requested never clears deadline", 30, -1, true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lockToken string
			held := func(context.Context) {
				t.Helper()
				token, err := r.Get(rediskey.LockSandbox(id))
				require.NoError(t, err)
				require.NotEmpty(t, token)
				if lockToken == "" {
					lockToken = token
				}
				require.Equal(t, lockToken, token)
			}
			provider := &connectTimeoutProvider{
				policy: IdlePolicy{SandboxID: id, PolicyID: "p", TimeoutSeconds: tc.stored},
				held:   held,
			}
			SetTimeoutProvider(provider)
			t.Cleanup(func() { SetTimeoutProvider(nil) })
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFuncReturn(pausesnap.GetBySandbox, nil, pausesnap.ErrNotFound)
			patches.ApplyFuncReturn(cubelet.GetCubeletAddr, "node-rpc")
			synced := false
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(ctx context.Context, ep string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				held(ctx)
				require.Equal(t, "idle_sync", req.Annotations[constants.CubeAnnotationsUpdateAction])
				require.Equal(t, "node-rpc", ep)
				synced = true
				return &cubebox.UpdateCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
			})
			rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: id, Timeout: int32(tc.want), MinimumRemaining: true})
			require.False(t, r.Exists(rediskey.LockSandbox(id)))
			require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
			if provider.called != tc.change || provider.lastTimeoutSeconds != tc.window {
				t.Fatalf("wrote=%t want=%t, window=%d want=%d", provider.called, tc.change, provider.lastTimeoutSeconds, tc.window)
			}
			if tc.change != synced {
				t.Fatalf("synced=%t want=%t", synced, tc.change)
			}
		})
	}
}

// A connect on a sandbox that still has a pause binding reconciles it against
// the node first, as Pause does. It goes on only when the node reports the
// sandbox running and the binding is gone.
func TestConnectMinimumReconcilesLeftoverPauseBinding(t *testing.T) {
	const id = "sb-connect-leftover"
	r := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("connect-leftover", &config.RedisConf{Nodes: r.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patch := gomonkey.ApplyFuncReturn(wrapredis.GetRedis, pool)
	t.Cleanup(patch.Reset)
	seedCache(t, id, "127.0.0.1")
	r.HSet(rediskey.SandboxProxy(id), "HostID", "node", "SandboxIP", "192.0.2.1")
	r.HSet(rediskey.NodeEndpoint(), "node", "127.0.0.1")
	running, paused, pausing := cubebox.ContainerState_CONTAINER_RUNNING, cubebox.ContainerState_CONTAINER_PAUSED, cubebox.ContainerState_CONTAINER_PAUSING
	for _, tc := range []struct {
		name       string
		status     string
		lastError  string
		state      cubebox.ContainerState
		probeError bool
		probes     int
		after      string // status of the binding afterwards; empty when it is gone
	}{
		{name: "pause outcome unknown, node running", status: pausesnap.StatusCreating, state: running, probes: 1},
		{name: "pause timed out, node running", status: pausesnap.StatusFailed, lastError: "pause RPC deadline exceeded", state: running, probes: 1},
		{name: "left by a resume, node running", status: pausesnap.StatusReady, state: running, probes: 1},
		{name: "pause outcome unknown, node paused", status: pausesnap.StatusCreating, state: paused, probes: 1, after: pausesnap.StatusReady},
		{name: "pause outcome unknown, node pausing", status: pausesnap.StatusCreating, state: pausing, probes: 1, after: pausesnap.StatusCreating},
		{name: "pause outcome unknown, node unreachable", status: pausesnap.StatusCreating, probeError: true, probes: 1, after: pausesnap.StatusCreating},
		{name: "pause failed on the node", status: pausesnap.StatusFailed, lastError: "snapshot creation failed", state: running, after: pausesnap.StatusFailed},
		{name: "paused", status: pausesnap.StatusReady, state: paused, probes: 1, after: pausesnap.StatusReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newPauseSnapTestDB(t)
			require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
				SandboxID: id, SnapshotID: "snapshot", Status: tc.status, LastError: tc.lastError,
				NodeID: "node", NodeIP: "127.0.0.1", InstanceType: "cubebox", Backend: "xfs",
			}).Error)
			provider := &connectTimeoutProvider{
				policy: IdlePolicy{SandboxID: id, PolicyID: "p", TimeoutSeconds: 30},
				held:   func(context.Context) {},
			}
			SetTimeoutProvider(provider)
			t.Cleanup(func() { SetTimeoutProvider(nil) })
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(localcache.GetNode, func(nodeID string) (*node.Node, bool) {
				return &node.Node{InsID: nodeID, IP: "127.0.0.1", Healthy: true}, true
			})
			patches.ApplyFuncReturn(cubelet.GetCubeletAddr, "node-rpc")
			probes, synced := 0, false
			patches.ApplyFunc(cubelet.List, func(_ context.Context, ep string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				probes++
				require.Equal(t, "node-rpc", ep)
				require.Equal(t, id, req.GetId())
				if tc.probeError {
					return nil, errors.New("probe unavailable")
				}
				return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
					Id:         id,
					Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snapshot"},
					Containers: []*cubebox.Container{{Id: id, State: tc.state}},
				}}}, nil
			})
			patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "xfs"}, nil)
			patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				require.Equal(t, "idle_sync", req.Annotations[constants.CubeAnnotationsUpdateAction])
				synced = true
				return &cubebox.UpdateCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
			})

			rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{RequestID: "request", SandboxID: id, Timeout: 600, MinimumRemaining: true})

			require.False(t, r.Exists(rediskey.LockSandbox(id)))
			require.Equal(t, tc.probes, probes)
			rec, err := pausesnap.GetBySandbox(context.Background(), id)
			if tc.after == "" {
				require.ErrorIs(t, err, pausesnap.ErrNotFound)
				require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode, rsp.Ret.RetMsg)
				require.True(t, provider.called)
				require.Equal(t, 600, provider.lastTimeoutSeconds)
				require.True(t, synced)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.after, rec.Status)
			require.Equal(t, int(errorcode.ErrorCode_MasterInternalError), rsp.Ret.RetCode)
			require.Equal(t, "sandbox may be paused or transitioning", rsp.Ret.RetMsg)
			require.False(t, provider.called)
			require.False(t, synced)
		})
	}
}

func TestTimeoutDuringPendingPauseBindingOperationDoesNotReplacePolicy(t *testing.T) {
	const id = "sb-pending-binding-operation"
	provider := &mockTimeoutProvider{}
	SetTimeoutProvider(provider)
	t.Cleanup(func() { SetTimeoutProvider(nil) })
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	record := &pausesnap.Record{SandboxID: id, Status: pausesnap.StatusResuming}
	patches.ApplyFuncReturn(pausesnap.GetBySandbox, record, nil)
	ret := &types.Ret{}
	if endAt := updateTimeout(context.Background(), id, 60, ret); endAt != 0 || ret.RetCode != int(errorcode.ErrorCode_Conflict) || provider.called {
		t.Fatalf("status=%s endAt=%d, ret=%+v, wrote policy=%t", record.Status, endAt, ret, provider.called)
	}
}

func TestSyncNodeIdleTimerRetriesTransientError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	attempts := 0
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, ep string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		attempts++
		if ep != "192.0.2.10" || req.GetAnnotations()[idleAnnoPolicyID] != "pol-2" || req.GetAnnotations()[idleAnnoTimeoutSeconds] != "30" {
			t.Fatalf("unexpected idle_sync call ep=%s ann=%v", ep, req.GetAnnotations())
		}
		if attempts < 2 {
			return nil, errors.New("transient rpc error")
		}
		return &cubebox.UpdateCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})
	syncNodeIdleTimer(context.Background(), "sb-1", "node-1", "192.0.2.10", "cubebox", "pol-2", 30)
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

type legacyBootstrapTimeoutProvider struct {
	TimeoutProvider
	committed map[string]IdlePolicy
	legacy    map[string]bool
	upgraded  []string
}

func (p *legacyBootstrapTimeoutProvider) LookupIdlePolicies(_ context.Context, ids []string) (map[string]IdlePolicy, error) {
	out := make(map[string]IdlePolicy, len(ids))
	for _, id := range ids {
		if pol, ok := p.committed[id]; ok {
			out[id] = pol
		}
	}
	return out, nil
}

func (p *legacyBootstrapTimeoutProvider) LookupDeadlines(_ context.Context, ids []string) (map[string]DeadlineInfo, error) {
	out := make(map[string]DeadlineInfo, len(ids))
	for _, id := range ids {
		if p.legacy[id] {
			secs := 300
			out[id] = DeadlineInfo{Found: true, TimeoutSeconds: &secs}
		}
	}
	return out, nil
}

func (p *legacyBootstrapTimeoutProvider) UpgradeIdlePolicy(_ context.Context, id string) (IdlePolicy, error) {
	p.upgraded = append(p.upgraded, id)
	if id == "sb-legacy" {
		return IdlePolicy{SandboxID: id, PolicyID: "pol-upgraded", TimeoutSeconds: 300}, nil
	}
	return IdlePolicy{}, nil
}

func TestNodeIdlePoliciesUpgradesLegacyRunningSandbox(t *testing.T) {
	tp := &legacyBootstrapTimeoutProvider{
		committed: map[string]IdlePolicy{
			"sb-new": {SandboxID: "sb-new", PolicyID: "pol-new", TimeoutSeconds: 60},
		},
		legacy: map[string]bool{
			"sb-legacy":    true,
			"sb-contended": true,
		},
	}
	old := getTimeoutProvider()
	SetTimeoutProvider(tp)
	t.Cleanup(func() { SetTimeoutProvider(old) })

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	var locked []string
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, id string, _ sandboxlock.Options, fn func(context.Context) error) error {
		locked = append(locked, id)
		if id == "sb-contended" {
			return sandboxlock.ErrLockNotAcquired
		}
		return fn(ctx)
	})
	patches.ApplyFunc(localcache.ReadPublishedRoute, func(id string) (map[string]string, error) {
		switch id {
		case "sb-new", "sb-legacy", "sb-missing", "sb-contended":
			return map[string]string{"HostID": "node-1", "SandboxIP": "10.0.0.5"}, nil
		case "sb-paused":
			return map[string]string{"HostID": "node-1"}, nil // no dial fields
		case "sb-foreign":
			return map[string]string{"HostID": "node-2", "SandboxIP": "10.0.0.6"}, nil
		default:
			return map[string]string{}, nil
		}
	})

	got, retryIDs, err := NodeIdlePolicies(context.Background(), "node-1", []string{"sb-new", "sb-legacy", "sb-missing", "sb-contended", "sb-paused", "sb-foreign"})
	if err != nil {
		t.Fatalf("NodeIdlePolicies: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d policies (%+v), want 2", len(got), got)
	}
	if len(retryIDs) != 1 || retryIDs[0] != "sb-contended" {
		t.Fatalf("retryIDs = %v, want [sb-contended]", retryIDs)
	}
	if len(locked) != 2 || locked[0] != "sb-legacy" || locked[1] != "sb-contended" {
		t.Fatalf("locked = %v, want [sb-legacy sb-contended] (absent rows must not lock)", locked)
	}
	if len(tp.upgraded) != 1 || tp.upgraded[0] != "sb-legacy" {
		t.Fatalf("upgraded = %v, want [sb-legacy]", tp.upgraded)
	}
}

func TestConstructCubeletReqSkipsIdleAnnotationsOnEvacuationReplay(t *testing.T) {
	ensureSandboxTestConfig(t)
	timeout := 120
	req := &types.CreateCubeSandboxReq{
		Request:      &types.Request{RequestID: "req-evac"},
		InstanceType: "cubebox",
		Timeout:      &timeout,
		Annotations:  map[string]string{},
		Containers: []*types.Container{{
			Name:      "ctr-1",
			Resources: &types.Resource{Cpu: "1", Mem: "1Gi"},
			Image:     &types.ImageSpec{Image: "busybox:latest"},
		}},
	}
	normal, err := ConstructCubeletReq(context.Background(), req)
	if err != nil {
		t.Fatalf("ConstructCubeletReq(normal): %v", err)
	}
	if normal.GetAnnotations()[idleAnnoPolicyID] == "" || normal.GetAnnotations()[idleAnnoTimeoutSeconds] != "120" {
		t.Fatalf("normal Create missing idle annotations: %v", normal.GetAnnotations())
	}

	replay, err := ConstructCubeletReq(withEvacuationReplay(context.Background()), req)
	if err != nil {
		t.Fatalf("ConstructCubeletReq(evac): %v", err)
	}
	if _, ok := replay.GetAnnotations()[idleAnnoPolicyID]; ok {
		t.Fatalf("evacuation replay must not stamp stale idleAnnoPolicyID: %v", replay.GetAnnotations())
	}
	if _, ok := replay.GetAnnotations()[idleAnnoTimeoutSeconds]; ok {
		t.Fatalf("evacuation replay must not stamp stale idleAnnoTimeoutSeconds: %v", replay.GetAnnotations())
	}
}

func runningTimeoutFixture(t *testing.T, provider TimeoutProvider) {
	t.Helper()
	patch := gomonkey.NewPatches()
	t.Cleanup(patch.Reset)
	patch.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patch.ApplyFuncReturn(pausesnap.GetBySandbox, nil, pausesnap.ErrNotFound)
	old := getTimeoutProvider()
	SetTimeoutProvider(provider)
	t.Cleanup(func() { SetTimeoutProvider(old) })
}

func TestSetTimeoutValidationAllowsZero(t *testing.T) {
	runningTimeoutFixture(t, &mockTimeoutProvider{returnEndAt: time.Now().UnixMilli()})
	const sandboxID = "sb-timeout-zero-validation"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-zero",
		SandboxID: sandboxID,
		Timeout:   0,
	})

	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		t.Fatalf("timeout=0 should be accepted, got ret=%+v", rsp.Ret)
	}
	if rsp.EndAt <= 0 {
		t.Fatalf("timeout=0 should return an immediate endAt, got %d", rsp.EndAt)
	}
}

func TestSetTimeoutValidationRejectsNegative(t *testing.T) {
	// Only -1 (NeverTimeout) is accepted as a valid negative value.
	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-negative",
		SandboxID: "sb-timeout-negative-validation",
		Timeout:   -2,
	})

	if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) {
		t.Fatalf("timeout<-1 should be rejected as params error, got ret=%+v", rsp.Ret)
	}
}

func TestRefreshValidationRejectsNonPositiveDuration(t *testing.T) {
	for _, duration := range []int32{0, -1} {
		rsp := Refresh(context.Background(), &types.RefreshSandboxRequest{
			RequestID: "req-invalid-duration",
			SandboxID: "sandbox-does-not-need-resolution",
			Duration:  duration,
		})

		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) {
			t.Fatalf("duration=%d should be rejected as params error, got ret=%+v", duration, rsp.Ret)
		}
	}
}

func TestTimeoutValidationPrecedesSandboxIDResolution(t *testing.T) {
	const unresolvedSandboxID = " "
	ctx := context.Background()
	// A whitespace-only ID passes the initial non-empty check, but normalization
	// deterministically rejects it before consulting cache or cluster state.

	t.Run("set timeout", func(t *testing.T) {
		rsp := SetTimeout(ctx, &types.SetTimeoutRequest{
			RequestID: "req-invalid-timeout-and-sandbox-id",
			SandboxID: unresolvedSandboxID,
			Timeout:   -2,
		})

		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "timeout must be >= -1 (use -1 for never timeout)" {
			t.Fatalf("timeout validation should take precedence, got ret=%+v", rsp.Ret)
		}
	})

	t.Run("refresh", func(t *testing.T) {
		rsp := Refresh(ctx, &types.RefreshSandboxRequest{
			RequestID: "req-invalid-duration-and-sandbox-id",
			SandboxID: unresolvedSandboxID,
			Duration:  0,
		})

		if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterParamsError) ||
			rsp.Ret.RetMsg != "duration must be positive (seconds)" {
			t.Fatalf("duration validation should take precedence, got ret=%+v", rsp.Ret)
		}
	})
}

func TestSetTimeoutMissingStoreRejectsNeverTimeout(t *testing.T) {
	runningTimeoutFixture(t, nil)
	const sandboxID = "sb-timeout-never-validation"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-never",
		SandboxID: sandboxID,
		Timeout:   types.NeverTimeout,
	})

	if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterInternalError) {
		t.Fatalf("missing policy store must fail the request, got ret=%+v", rsp.Ret)
	}
	if rsp.EndAt != 0 {
		t.Fatalf("timeout=-1 (NeverTimeout) must return EndAt=0 (never expires), got %d", rsp.EndAt)
	}
}

func TestTimeoutRejectsTombstonedSandbox(t *testing.T) {
	const sandboxID = "sb-timeout-tombstoned"
	localcache.DeleteSandboxCache(sandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	localcache.TombstoneSandboxCache(sandboxID)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return nil, false
	})

	ctx := context.Background()

	rsp := SetTimeout(ctx, &types.SetTimeoutRequest{
		RequestID: "req-tombstoned",
		SandboxID: sandboxID,
		Timeout:   60,
	})
	if rsp.Ret.RetCode != int(errorcode.ErrorCode_NotFound) {
		t.Fatalf("SetTimeout on tombstoned sandbox should be NotFound, got ret=%+v", rsp.Ret)
	}

	refreshRsp := Refresh(ctx, &types.RefreshSandboxRequest{
		RequestID: "req-tombstoned",
		SandboxID: sandboxID,
		Duration:  60,
	})
	if refreshRsp.Ret.RetCode != int(errorcode.ErrorCode_NotFound) {
		t.Fatalf("Refresh on tombstoned sandbox should be NotFound, got ret=%+v", refreshRsp.Ret)
	}
}

type mockTimeoutProvider struct {
	called             bool
	lastSandboxID      string
	lastTimeoutSeconds int
	returnEndAt        int64
	returnEndAts       map[string]int64
	returnDeadlines    map[string]DeadlineInfo
	returnErr          error
	lookupCalls        int
	batchLookupCalls   int
	lastLookupIDs      []string
}

func (m *mockTimeoutProvider) RefreshTimeout(ctx context.Context, sandboxID string, timeoutSeconds int) (int64, error) {
	m.called = true
	m.lastSandboxID = sandboxID
	m.lastTimeoutSeconds = timeoutSeconds
	return m.returnEndAt, m.returnErr
}

func (m *mockTimeoutProvider) LookupEndAt(ctx context.Context, sandboxID string) (int64, error) {
	m.lookupCalls++
	return m.returnEndAt, m.returnErr
}

func (m *mockTimeoutProvider) LookupDeadlines(ctx context.Context, sandboxIDs []string) (map[string]DeadlineInfo, error) {
	m.batchLookupCalls++
	m.lastLookupIDs = append([]string(nil), sandboxIDs...)
	if m.returnDeadlines != nil {
		return m.returnDeadlines, m.returnErr
	}
	out := make(map[string]DeadlineInfo, len(sandboxIDs))
	for _, sandboxID := range sandboxIDs {
		if m.returnEndAts != nil {
			if v, ok := m.returnEndAts[sandboxID]; ok {
				out[sandboxID] = DeadlineInfo{EndAtMs: v, Found: true}
			}
			continue
		}
		out[sandboxID] = DeadlineInfo{EndAtMs: m.returnEndAt, Found: true}
	}
	return out, m.returnErr
}

func (m *mockTimeoutProvider) LookupIdlePolicies(context.Context, []string) (map[string]IdlePolicy, error) {
	return map[string]IdlePolicy{}, m.returnErr
}

func (m *mockTimeoutProvider) UpgradeIdlePolicy(context.Context, string) (IdlePolicy, error) {
	return IdlePolicy{}, m.returnErr
}

func TestSetTimeoutWithInstalledProviderAllowsNeverTimeout(t *testing.T) {
	const sandboxID = "sb-timeout-never-provider"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	provider := &mockTimeoutProvider{returnEndAt: 0}
	runningTimeoutFixture(t, provider)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-never-provider",
		SandboxID: sandboxID,
		Timeout:   types.NeverTimeout,
	})

	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		t.Fatalf("timeout=-1 should be accepted, got ret=%+v", rsp.Ret)
	}
	if rsp.EndAt != 0 {
		t.Fatalf("expected EndAt=0, got %d", rsp.EndAt)
	}
	if provider.lastSandboxID != sandboxID {
		t.Fatalf("expected provider called with sandboxID=%s, got %s", sandboxID, provider.lastSandboxID)
	}
	if provider.lastTimeoutSeconds != types.NeverTimeout {
		t.Fatalf("expected provider called with timeoutSeconds=-1, got %d", provider.lastTimeoutSeconds)
	}
}

func TestSetTimeoutPropagatesPolicyWriteError(t *testing.T) {
	const sandboxID = "sb-timeout-never-provider-err"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	provider := &mockTimeoutProvider{returnErr: errors.New("mock provider error")}
	runningTimeoutFixture(t, provider)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-never-provider-err",
		SandboxID: sandboxID,
		Timeout:   types.NeverTimeout,
	})

	if rsp.Ret.RetCode != int(errorcode.ErrorCode_MasterInternalError) || rsp.EndAt != 0 || !provider.called {
		t.Fatalf("uncommitted timeout must fail, got %+v", rsp)
	}
}

func TestSetTimeoutWithInstalledProviderNonZeroEndAtNormalizesToZero(t *testing.T) {
	const sandboxID = "sb-timeout-never-provider-nonzero"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	// Even if a custom provider returns a spurious non-zero EndAt for -1, SetTimeout normalizes it to 0.
	provider := &mockTimeoutProvider{returnEndAt: 123456789}
	runningTimeoutFixture(t, provider)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-never-provider-nonzero",
		SandboxID: sandboxID,
		Timeout:   types.NeverTimeout,
	})

	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		t.Fatalf("timeout=-1 should be accepted, got ret=%+v", rsp.Ret)
	}
	if rsp.EndAt != 0 {
		t.Fatalf("expected EndAt=0 normalized despite provider returning %d, got %d", provider.returnEndAt, rsp.EndAt)
	}
}

// TestTimeoutFollowsRouteResolution covers a peer's destroy reaching SetTimeout
// and Refresh through the shared resolver.
func TestTimeoutFollowsRouteResolution(t *testing.T) {
	runningTimeoutFixture(t, &mockTimeoutProvider{returnEndAt: time.Now().Add(time.Minute).UnixMilli()})
	const id = "sb-timeout-route"
	tests := []struct {
		name  string
		gone  bool
		proxy *basetypes.SandboxProxyMap
		gate  bool
		want  int
	}{
		{name: "peer destroy confirmed", gone: true, gate: true, want: int(errorcode.ErrorCode_NotFound)},
		{name: "read unsure keeps the route", want: int(errorcode.ErrorCode_Success)},
		{name: "proxy still names a host", proxy: &basetypes.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.1"},
			gate: true, want: int(errorcode.ErrorCode_Success)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seedCache(t, id, "10.0.0.9")
			localcache.ExpireSandboxCache(id)
			countProxyReads(t, tt.proxy)
			stubProxyRouteGone(t, tt.gone)
			stubRouteReadGate(t, tt.gate)

			set := SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: id, Timeout: 60})
			if set.Ret.RetCode != tt.want {
				t.Fatalf("SetTimeout ret=%+v, want %d", set.Ret, tt.want)
			}
			refresh := Refresh(context.Background(), &types.RefreshSandboxRequest{SandboxID: id, Duration: 60})
			if refresh.Ret.RetCode != tt.want {
				t.Fatalf("Refresh ret=%+v, want %d", refresh.Ret, tt.want)
			}
		})
	}
}

func TestSyncNodeIdleTimerToleratesUnsupportedOlderCubelet(t *testing.T) {
	calls := 0
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFuncReturn(cubelet.GetCubeletAddr, "node-rpc")
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, _ string, _ *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		calls++
		return &cubebox.UpdateCubeSandboxResponse{
			Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat, RetMsg: "invalid update action"},
		}, nil
	})

	err := syncNodeIdleTimer(context.Background(), "sb-old-node", "node-1", "10.0.0.1", "cubebox", "pol-1", 30)
	require.NoError(t, err)
	require.Equal(t, 1, calls, "older Cubelet returning InvalidParamFormat must not be retried")
}
