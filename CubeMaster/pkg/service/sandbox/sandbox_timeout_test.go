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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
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
	nowMS := time.Now().UnixMilli()
	for _, tc := range []struct {
		name          string
		stored, want  int
		createdAtMS   int64
		ms, ageMS     string
		obsReady      string
		revision      string
		query, change bool
		window        int
		fail          bool
	}{
		{"traffic kept the window long enough", 600, 30, 0, "590000", "", "", "p", true, false, 0, false},
		{"never shorten on subsequent traffic", 600, 30, 0, "1000", "", "", "p", true, true, 600, false},
		{"larger request", 30, 600, 0, "1000", "", "", "p", true, true, 600, false},
		{"on-demand idle_age_ms keeps window", 600, 30, nowMS - 500, "", "500", "", "p", true, false, 0, false},
		{"on-demand idle_age_ms extends window", 30, 600, nowMS - 500, "", "500", "", "p", true, true, 600, false},
		{"on-demand idle_age_ms honors recent policy reset", 600, 300, nowMS - 1000, "", "550000", "", "p", true, false, 0, false},
		{"observation_ready=false keeps longer window", 600, 30, nowMS - 500, "", "", "false", "p", true, false, 0, false},
		{"observation_ready=false extends shorter window", 30, 600, nowMS - 500, "", "", "false", "p", true, true, 600, false},
		{"stored never", -1, 30, 0, "", "", "", "", false, false, 0, false},
		{"requested never", 30, -1, 0, "", "", "", "", false, true, -1, false},
		{"stale node revision", 600, 30, 0, "590000", "", "", "old", true, false, 0, true},
		{"invalid duration", 600, 30, 0, "600001", "", "", "p", true, false, 0, true},
		{"observation unavailable", 600, 30, 0, "", "", "", "", true, false, 0, true},
		{"revision without remaining proof", 600, 30, 0, "", "", "", "p", true, false, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := func(ctx context.Context) {
				t.Helper()
				token, err := r.Get(rediskey.LockSandbox(id))
				require.NoError(t, err)
				require.NotEmpty(t, token)
				require.Equal(t, token, sandboxlock.Holder(ctx))
			}
			provider := &connectTimeoutProvider{
				policy: IdlePolicy{SandboxID: id, PolicyID: "p", TimeoutSeconds: tc.stored, CreatedAtMS: tc.createdAtMS},
				held:   held,
			}
			SetTimeoutProvider(provider)
			t.Cleanup(func() { SetTimeoutProvider(nil) })
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFuncReturn(pausesnap.GetBySandbox, nil, pausesnap.ErrNotFound)
			patches.ApplyFuncReturn(cubelet.GetCubeletAddr, "node-rpc")
			queried := false
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(ctx context.Context, ep string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				held(ctx)
				queried = true
				if ep != "node-rpc" || req.SandboxID != id || req.Annotations["cube.master.idle.policy_id"] != "p" || req.Annotations["cube.master.idle.node_id"] != "node" {
					t.Fatalf("wrong node or policy: %s %+v", ep, req)
				}
				ext := map[string][]byte{}
				if tc.revision != "" {
					ext["cube.master.idle.policy_id"] = []byte(tc.revision)
				}
				if tc.ms != "" {
					ext["cube.master.idle.remaining_ms"] = []byte(tc.ms)
				}
				if tc.ageMS != "" {
					ext["cube.master.idle.idle_age_ms"] = []byte(tc.ageMS)
				}
				if tc.obsReady != "" {
					ext["cube.master.idle.observation_ready"] = []byte(tc.obsReady)
				}
				return &cubebox.UpdateCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}, ExtInfo: ext}, nil
			})
			rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: id, Timeout: int32(tc.want), MinimumRemaining: true})
			require.False(t, r.Exists(rediskey.LockSandbox(id)))
			if (rsp.Ret.RetCode != int(errorcode.ErrorCode_Success)) != tc.fail || queried != tc.query || provider.called != tc.change || provider.lastTimeoutSeconds != tc.window {
				t.Fatalf("response=%+v, queried=%t, wrote=%t, window=%d", rsp.Ret, queried, provider.called, provider.lastTimeoutSeconds)
			}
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
	record := &pausesnap.Record{SandboxID: id}
	patches.ApplyFuncReturn(pausesnap.GetBySandbox, record, nil)
	for _, status := range []string{"EXPIRY_CONFIRMED", pausesnap.StatusResuming} {
		record.Status = status
		ret := &types.Ret{}
		if endAt := updateTimeout(context.Background(), id, 60, ret); endAt != 0 || ret.RetCode != int(errorcode.ErrorCode_Conflict) || provider.called {
			t.Fatalf("status=%s endAt=%d, ret=%+v, wrote policy=%t", status, endAt, ret, provider.called)
		}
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

func (m *mockTimeoutProvider) CleanupPolicyID(context.Context, string) (string, error) {
	return "", m.returnErr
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
