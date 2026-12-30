// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/queueworker"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	ec "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type timeoutFixture struct {
	end int64
	err error
}

func (p timeoutFixture) RefreshTimeout(context.Context, string, int) (int64, error) {
	return p.end, p.err
}
func (p timeoutFixture) LookupEndAt(context.Context, string) (int64, error) { return p.end, p.err }
func (p timeoutFixture) LookupDeadlines(context.Context, []string) (map[string]DeadlineInfo, error) {
	return map[string]DeadlineInfo{}, p.err
}
func (p timeoutFixture) LookupIdlePolicies(context.Context, []string) (map[string]IdlePolicy, error) {
	return map[string]IdlePolicy{}, p.err
}
func (p timeoutFixture) UpgradeIdlePolicy(context.Context, string) (IdlePolicy, error) {
	return IdlePolicy{}, p.err
}
func readUpdateDestroyEvent(t *testing.T, p *webhook.BufferedPublisher) map[string]any {
	t.Helper()
	select {
	case c := <-p.Events():
		d, e := webhook.MapToProtocol(c)
		require.NoError(t, e)
		ev, e := webhook.Encode(c, d)
		require.NoError(t, e)
		var body map[string]any
		require.NoError(t, json.Unmarshal(ev.Body(), &body))
		return body
	default:
		t.Fatal("missing event")
		return nil
	}
}
func TestTimeoutWebhookRequiresCommittedDeadline(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	runningTimeoutFixture(t, nil)
	localcache.SetSandboxCache("sb-timeout", &localcache.SandboxCache{SandboxID: "sb-timeout", HostIP: "127.0.0.1"})
	defer localcache.DeleteSandboxCache("sb-timeout")
	old := getTimeoutProvider()
	defer SetTimeoutProvider(old)
	for _, tc := range []struct {
		name     string
		provider TimeoutProvider
		value    int32
		event    bool
	}{
		{"finite", timeoutFixture{1700000000123, nil}, 5, true},
		{"zero", timeoutFixture{1700000000123, nil}, 0, true},
		{"infinite", timeoutFixture{0, nil}, -1, false},
		{"provider-error", timeoutFixture{0, errors.New("read")}, 5, false},
		{"missing-provider", nil, 5, false},
		{"unconfirmed-deadline", timeoutFixture{0, nil}, 5, false},
		{"invalid", timeoutFixture{1700000000123, nil}, -2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := lifecycleBuffer(t)
			SetTimeoutProvider(tc.provider)
			rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: "sb-timeout", Timeout: tc.value})
			if tc.event || tc.name == "infinite" {
				require.Equal(t, 200, rsp.Ret.RetCode)
			} else {
				require.NotEqual(t, 200, rsp.Ret.RetCode)
			}
			if tc.event {
				require.Positive(t, rsp.EndAt)
				body := readUpdateDestroyEvent(t, p)
				require.Equal(t, "sb-timeout", body["sandbox_id"])
				require.Equal(t, time.UnixMilli(rsp.EndAt).UTC().Format(time.RFC3339), body["event_data"].(map[string]any)["set_timeout"])
				require.EqualValues(t, 1700000000123, rsp.EndAt)
			}
			require.Empty(t, p.Events())
		})
	}
	p := lifecycleBuffer(t)
	SetTimeoutProvider(timeoutFixture{1700000000123, nil})
	for i := 0; i < 2; i++ {
		rsp := Refresh(context.Background(), &types.RefreshSandboxRequest{SandboxID: "sb-timeout", Duration: 5})
		require.Equal(t, 200, rsp.Ret.RetCode)
		readUpdateDestroyEvent(t, p)
	}
	require.Empty(t, p.Events())
}

// Existing business seams are controlled; all producer entrypoints, capture,
// background encoding and (in Runtime tests) delivery are real.
type destroyFixture struct {
	patches                   *gomonkey.Patches
	spec                      *types.CreateCubeSandboxReq
	node                      bool
	rpcErr, specErr, proxyErr error
	enqueueErr                error
	nilReply                  bool
	pending                   *task.Task
	nodeCalls, specReads      int
	order                     []string
	purges                    []string
	readErr                   error
	loseStoreAfterApply       bool
	installed                 *cubebox.CubeNetworkConfig
	pause                     *pausesnap.Record
	pauseErr                  error
	rejectNetwork             ec.ErrorCode
	failRollback              bool
}

type capturedDestroyQueue struct {
	queueworker.QueueWorker
	fixture *destroyFixture
}

func (q *capturedDestroyQueue) Push(value interface{}) error {
	if q.fixture.enqueueErr != nil {
		return q.fixture.enqueueErr
	}
	q.fixture.pending = value.(*task.Task)
	return nil
}

func setupDestroyFixture(t *testing.T) *destroyFixture {
	f := &destroyFixture{patches: gomonkey.NewPatches(), spec: lifecycleSpec(), node: true}
	p := f.patches
	t.Cleanup(p.Reset)
	cfg := &config.Config{Common: &config.CommonConf{AsyncTaskQueueSize: 4, AsyncTaskWorkerNum: 4, CollectMetricInterval: time.Millisecond}, CubeletConf: &config.CubeletConf{MaxRetries: 1, LoopMaxRetries: 1}}
	p.ApplyFunc(config.GetConfig, func() *config.Config { return cfg })
	p.ApplyFunc(ResolveSandboxID, func(_ context.Context, id string) (string, error) { return id, nil })
	p.ApplyFunc(localcache.GetSandboxCache, func(string) *localcache.SandboxCache {
		return &localcache.SandboxCache{SandboxID: "sb-destroy", HostIP: "127.0.0.1"}
	})
	p.ApplyFunc(localcache.IsCachedNodeRoutable, func(string, string) bool { return true })
	p.ApplyFunc(localcache.LoadSandboxCacheSnapshot, func(string) (*localcache.SandboxCache, localcache.SandboxCacheSnapshot) {
		return &localcache.SandboxCache{SandboxID: "sb-destroy", HostIP: "127.0.0.1"}, localcache.SandboxCacheSnapshot{}
	})
	p.ApplyFunc(localcache.GetNodesByIp, func(string) (*node.Node, bool) { return &node.Node{IP: "127.0.0.1"}, f.node })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(string) string { return "127.0.0.1:1" })
	p.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	p.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		f.specReads++
		f.order = append(f.order, "spec-get")
		if f.readErr != nil || f.spec == nil {
			return nil, f.readErr
		}
		// Reads in production are detached from the durable row.
		copy := *f.spec
		copy.CubeNetworkConfig = f.spec.CubeNetworkConfig.DeepCopy()
		return &copy, nil
	})
	p.ApplyFunc(sandboxspec.Put, func(_ context.Context, _ string, spec *types.CreateCubeSandboxReq, _ sandboxspec.PutOptions) error {
		f.order = append(f.order, "spec-put")
		if f.specErr == nil {
			copy := *spec
			copy.CubeNetworkConfig = spec.CubeNetworkConfig.DeepCopy()
			f.spec = &copy
		}
		return f.specErr
	})
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		if f.pause != nil || f.pauseErr != nil {
			return f.pause, f.pauseErr
		}
		return nil, pausesnap.ErrNotFound
	})
	p.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(context.Context, string, string, string, *pausesnap.Record) (bool, error) { return false, nil })
	p.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error { f.order = append(f.order, "proxy-delete"); return f.proxyErr })
	// Patching the function itself covers both the sync (sandbox) and async
	// (task) destroy paths, which hold it in package variables.
	p.ApplyFunc(cubeproxy.PurgeRouteCache, func(_ context.Context, sandboxID, nodeIP string) error {
		f.order = append(f.order, "proxy-purge")
		f.purges = append(f.purges, sandboxID+"@"+nodeIP)
		return nil
	})
	p.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		f.nodeCalls++
		f.order = append(f.order, "node-destroy")
		if f.rpcErr != nil {
			return nil, f.rpcErr
		}
		if f.nilReply {
			return nil, nil
		}
		return &cubebox.DestroyCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_Success}}, nil
	})
	p.ApplyFunc(cubelet.Update, func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
		f.nodeCalls++
		f.order = append(f.order, "node-network")
		if f.rpcErr != nil {
			return nil, f.rpcErr
		}
		if f.nilReply {
			return nil, nil
		}
		if f.rejectNetwork != 0 {
			if f.failRollback {
				f.specErr = errors.New("storage unavailable on rollback")
			}
			return &cubebox.UpdateCubeSandboxResponse{Ret: &ec.Ret{RetCode: f.rejectNetwork}}, nil
		}
		f.installed = req.CubeNetworkConfig
		if f.loseStoreAfterApply {
			f.specErr = errors.New("storage unavailable after apply")
		}
		return &cubebox.UpdateCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_Success}}, nil
	})
	// Capture admission synchronously for deterministic boundary tests, behind
	// the real InitTask interface dispatch. The App test exercises the unwrapped
	// queue, real worker handler and its retry path separately.
	worker := queueworker.NewQueueWorker(&queueworker.Options{QueueSize: 4, WorkerNum: 4}, func(interface{}) error { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	task.InitTask(ctx, cfg, task.WithQueueWorkerFactory(func(options *queueworker.Options, _ queueworker.WorkHandler) queueworker.QueueWorker {
		require.Equal(t, 4, options.QueueSize)
		require.Equal(t, 4, options.WorkerNum)
		return &capturedDestroyQueue{QueueWorker: worker, fixture: f}
	}))
	t.Cleanup(func() { task.Stop(context.Background()); cancel() })
	return f
}
func networkFixture() *types.UpdateNetworkRequest {
	no := false
	return &types.UpdateNetworkRequest{SandboxID: "sb-destroy", InstanceType: "cubebox", CubeNetworkConfig: &types.CubeNetworkConfig{AllowInternetAccess: &no, AllowOut: []string{"8.8.8.8", "10.1.2.3/8", "*.Example.COM"}, DenyOut: []string{"1.2.3.4"}}}
}

// Install the process-wide patches once per isolated test. Reset only the
// state they capture between cases, so no case can call a previous fixture.
func (f *destroyFixture) resetNetworkCase() {
	*f = destroyFixture{patches: f.patches, spec: lifecycleSpec(), node: true}
}

func TestNetworkUpdateWithUnavailablePauseState(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	f.pauseErr = errors.New("pause storage unavailable")
	f.spec.CubeNetworkConfig = credentialNetwork()
	result := UpdateNetwork(context.Background(), networkFixture())
	require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), result.Ret.RetCode)
	require.Empty(t, f.order)
	require.Len(t, f.spec.CubeNetworkConfig.Credentials, 1)
}

func TestCredentialRevocationOnPausedSandbox(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	for _, tc := range []struct {
		name                        string
		paused                      bool
		code                        ec.ErrorCode
		rollbackFailure, wasPending bool
	}{
		{name: "paused with stale route", paused: true},
		{name: "node reports pause", code: ec.ErrorCode_Conflict},
		{name: "node rejects input", code: ec.ErrorCode_InvalidParamFormat},
		{name: "earlier pending state preserved", code: ec.ErrorCode_Conflict, wasPending: true},
		{name: "rollback unavailable", code: ec.ErrorCode_Conflict, rollbackFailure: true},
		{name: "partial apply possible", code: ec.ErrorCode_UpdateNetworkFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.resetNetworkCase()
			events := lifecycleBuffer(t)
			original := credentialNetwork()
			f.spec.CubeNetworkConfig = original.DeepCopy()
			f.spec.CredentialRevocationPending = tc.wasPending
			if tc.paused {
				f.pause = &pausesnap.Record{Status: pausesnap.StatusReady, NodeIP: "127.0.0.1"}
			}
			f.rejectNetwork = tc.code
			f.failRollback = tc.rollbackFailure
			result := UpdateNetwork(context.Background(), networkFixture())
			require.Empty(t, events.Events())
			require.Nil(t, f.installed)
			if tc.paused {
				require.Equal(t, int(errorcode.ErrorCode_Conflict), result.Ret.RetCode)
				require.Empty(t, f.order)
			} else if tc.rollbackFailure || tc.code == ec.ErrorCode_UpdateNetworkFailed {
				if tc.rollbackFailure {
					require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), result.Ret.RetCode)
				} else {
					require.Equal(t, int(tc.code), result.Ret.RetCode)
				}
				require.True(t, f.spec.CredentialRevocationPending)
				require.Empty(t, f.spec.CubeNetworkConfig.Credentials)
				return
			} else {
				require.Equal(t, int(tc.code), result.Ret.RetCode)
				require.Equal(t, []string{"spec-get", "spec-put", "node-network", "spec-put"}, f.order)
			}
			// Check the actual resume payload before rotating by name.
			ctx := context.Background()
			restored := loadResumeSandboxSpec(ctx, "sb-destroy")
			require.NotNil(t, restored)
			require.Equal(t, tc.wasPending, restored.CredentialRevocationPending)
			resume := &cubebox.RunCubeSandboxRequest{}
			fillResumeRecreateFields(ctx, "sb-destroy", resume, restored)
			require.Equal(t, mapCubeNetworkConfig(original), resume.CubeNetworkConfig)
			f.pause = nil
			f.rejectNetwork = 0
			req := networkFixture()
			req.CubeNetworkConfig = original.DeepCopy()
			c := req.CubeNetworkConfig.Credentials[0]
			c.Placeholder = ""
			c.Secret = "rotated"
			require.Equal(t, 200, UpdateNetwork(context.Background(), req).Ret.RetCode)
			require.Equal(t, original.Credentials[0].Placeholder, f.installed.Credentials[0].Placeholder)
			require.Equal(t, "rotated", f.installed.Credentials[0].Secret)
		})
	}
}

func TestCredentialRevocationAfterStorageFailure(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	for _, keepB := range []bool{true, false} {
		t.Run(map[bool]string{true: "partial", false: "all"}[keepB], func(t *testing.T) {
			f.resetNetworkCase()
			p := lifecycleBuffer(t)
			f.spec.CubeNetworkConfig = &types.CubeNetworkConfig{Credentials: []*cubebox.AgentCredential{
				{Name: "A", Placeholder: "cube_ph_" + strings.Repeat("a", 64), Secret: "old-A"},
				{Name: "B", Placeholder: "cube_ph_" + strings.Repeat("b", 64), Secret: "old-B"},
			}}
			// A fresh request on each call simulates a reconnected SDK handle.
			update := func(names ...string) int {
				req := networkFixture()
				if len(names) > 0 {
					req.CubeNetworkConfig.Rules = credentialRules()
				}
				for _, name := range names {
					req.CubeNetworkConfig.Credentials = append(req.CubeNetworkConfig.Credentials, &cubebox.AgentCredential{Name: name, Secret: "rotated-" + name, Header: true, AllowedHosts: []string{"api.test"}})
				}
				return UpdateNetwork(context.Background(), req).Ret.RetCode
			}
			var remain []string
			if keepB {
				remain = []string{"B"}
			}
			f.loseStoreAfterApply = true
			code := update(remain...)
			require.NotNil(t, f.installed)
			require.Len(t, f.installed.Credentials, len(remain))
			require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), code)
			require.Equal(t, []string{"spec-get", "spec-put", "node-network", "spec-put"}, f.order)
			require.True(t, f.spec.CredentialRevocationPending)
			require.Len(t, f.spec.CubeNetworkConfig.Credentials, len(remain))
			if keepB {
				require.Equal(t, "old-B", f.spec.CubeNetworkConfig.Credentials[0].Secret)
			}
			require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), update("A"))
			require.Equal(t, 1, f.nodeCalls)
			// Even the all-empty retry still requires a durable write.
			require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), update(remain...))
			require.Empty(t, p.Events())
			f.loseStoreAfterApply, f.specErr = false, nil
			require.Equal(t, 200, update(remain...))
			readUpdateDestroyEvent(t, p)
			require.False(t, f.spec.CredentialRevocationPending)
			require.Len(t, f.spec.CubeNetworkConfig.Credentials, len(remain))
			require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), update("A"))
			if keepB {
				require.Equal(t, "cube_ph_"+strings.Repeat("b", 64), f.installed.Credentials[0].Placeholder)
				require.Equal(t, "rotated-B", f.spec.CubeNetworkConfig.Credentials[0].Secret)
			} else {
				// Losing the response after commit must not make a repeated full
				// removal depend on a redundant database write.
				f.specErr = errors.New("unexpected second write")
				f.order = nil
				require.Equal(t, 200, update())
				require.Equal(t, []string{"spec-get", "node-network"}, f.order)
				require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), update("A"))
			}
		})
	}
}

func TestCredentialRevocationBeforeAcknowledgement(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	for _, fault := range []string{"read", "write", "rpc"} {
		t.Run(fault, func(t *testing.T) {
			f.resetNetworkCase()
			p := lifecycleBuffer(t)
			f.spec.CubeNetworkConfig = &types.CubeNetworkConfig{
				AllowOut:    []string{"old.example"},
				Credentials: []*cubebox.AgentCredential{{Name: "A", Placeholder: "cube_ph_" + strings.Repeat("a", 64)}},
			}
			failure := errors.New("unavailable")
			switch fault {
			case "read":
				f.readErr = failure
			case "write":
				f.specErr = failure
			case "rpc":
				f.rpcErr = failure
			}
			result := UpdateNetwork(context.Background(), networkFixture())
			require.NotEqual(t, 200, result.Ret.RetCode)
			require.Empty(t, p.Events())
			require.Equal(t, []string{"old.example"}, f.spec.CubeNetworkConfig.AllowOut)
			if fault == "rpc" {
				require.True(t, f.spec.CredentialRevocationPending)
				require.Empty(t, f.spec.CubeNetworkConfig.Credentials)
				require.Equal(t, 1, f.nodeCalls)
			} else {
				require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), result.Ret.RetCode)
				require.Len(t, f.spec.CubeNetworkConfig.Credentials, 1)
				require.Zero(t, f.nodeCalls)
			}
			f.readErr, f.specErr, f.rpcErr = nil, nil, nil
			require.Equal(t, 200, UpdateNetwork(context.Background(), networkFixture()).Ret.RetCode)
			require.False(t, f.spec.CredentialRevocationPending)
			require.Empty(t, f.spec.CubeNetworkConfig.Credentials)
			readUpdateDestroyEvent(t, p)
		})
	}
}

func TestLegacyNetworkUpdateWithoutStoredSpec(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	f.readErr = sandboxspec.ErrSandboxSpecNotFound
	req := networkFixture()
	require.Equal(t, 200, UpdateNetwork(context.Background(), req).Ret.RetCode)
	require.Equal(t, []string{"spec-get", "node-network"}, f.order)
	req.CubeNetworkConfig.Credentials = []*cubebox.AgentCredential{{Name: "KEY", Secret: "new"}}
	require.NotEqual(t, 200, UpdateNetwork(context.Background(), req).Ret.RetCode)
	f.readErr = errors.New("store unavailable")
	require.NotEqual(t, 200, UpdateNetwork(context.Background(), networkFixture()).Ret.RetCode)
	require.Equal(t, 1, f.nodeCalls)
}

func TestNetworkBoundary(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	for _, scenario := range []string{"success", "spec-write-fail", "spec-missing", "rpc-fail", "nil", "oversize", "same", "l7-empty", "mixed", "l7-only", "port-scoped"} {
		t.Run(scenario, func(t *testing.T) {
			f.resetNetworkCase()
			p := lifecycleBuffer(t)
			req := networkFixture()
			switch scenario {
			case "spec-write-fail":
				f.specErr = errors.New("spec")
			case "spec-missing":
				f.spec = nil
			case "rpc-fail":
				f.rpcErr = errors.New("rpc")
			case "nil":
				f.nilReply = true
			case "oversize":
				req.CubeNetworkConfig.AllowOut = []string{strings.Repeat("a", 17000)}
			case "l7-empty":
				req.CubeNetworkConfig = &types.CubeNetworkConfig{}
			case "port-scoped":
				req.CubeNetworkConfig.AllowOut = append(req.CubeNetworkConfig.AllowOut, "203.0.113.10/32:993:tcp", "IMAP.example.com:icmp")
			}
			if scenario == "mixed" || scenario == "l7-only" {
				if scenario == "l7-only" {
					req.CubeNetworkConfig = &types.CubeNetworkConfig{}
				}
				host := "private.example"
				req.CubeNetworkConfig.Rules = []*types.EgressRule{{Match: &types.EgressRuleMatch{Host: &host}, Action: &types.EgressRuleAction{Allow: true, Inject: []*types.EgressRuleInject{{Header: "Authorization", Secret: "never-export"}}}}}
			}
			before, _ := json.Marshal(req)
			rsp := UpdateNetwork(context.Background(), req)
			after, _ := json.Marshal(req)
			require.Equal(t, string(before), string(after))
			if scenario == "spec-missing" {
				require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), rsp.Ret.RetCode)
				require.Zero(t, f.nodeCalls)
				require.Empty(t, p.Events())
				return
			}
			if scenario == "rpc-fail" || scenario == "nil" || scenario == "oversize" {
				require.Empty(t, p.Events())
				return
			}
			require.Equal(t, 200, rsp.Ret.RetCode)
			body := readUpdateDestroyEvent(t, p)
			data := body["event_data"].(map[string]any)
			n := data["network_egress"].(map[string]any)
			if scenario == "port-scoped" {
				require.Len(t, n, 4)
				require.Equal(t, []any{"203.0.113.10:993:tcp", "imap.example.com:icmp"}, n["allowed_ports"])
			} else {
				require.Len(t, n, 3)
			}
			wire, _ := json.Marshal(body)
			require.NotContains(t, string(wire), "never-export")
			require.NotContains(t, string(wire), "private.example")
			if scenario != "l7-empty" && scenario != "l7-only" {
				require.Equal(t, []any{"0.0.0.0/0"}, n["denied_cidrs"])
				require.Equal(t, []any{"8.8.8.8/32", "10.0.0.0/8"}, n["allowed_cidrs"])
				require.Equal(t, []any{"*.example.com"}, n["allowed_domains"])
			}
			require.Equal(t, 1, f.specReads)
			if scenario == "same" {
				require.Equal(t, 200, UpdateNetwork(context.Background(), req).Ret.RetCode)
				readUpdateDestroyEvent(t, p)
			}
			require.Empty(t, p.Events())
		})
	}
}
func TestDestroyBoundary(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	for _, async := range []bool{false, true} {
		for _, scenario := range []string{"success", "rpc-fail", "nil", "node-missing", "cleanup-fail", "internal", "unknown", "timeout", "oversize"} {
			t.Run(scenario+map[bool]string{true: "/async", false: "/sync"}[async], func(t *testing.T) {
				f := setupDestroyFixture(t)
				p := lifecycleBuffer(t)
				task.SetWebhookPublisher(p)
				defer task.SetWebhookPublisher(nil)
				ctx := context.Background()
				reason := "request"
				switch scenario {
				case "rpc-fail":
					f.rpcErr = errors.New("rpc")
				case "nil":
					f.nilReply = true
				case "node-missing":
					f.node = false
				case "cleanup-fail":
					f.proxyErr = errors.New("proxy")
				case "internal":
					ctx = webhook.WithOrigin(ctx, webhook.OriginCreateFailover)
				case "unknown":
					reason = ""
				case "timeout":
					reason = "timeout"
				case "oversize":
					reason = strings.Repeat("r", 5000)
				}
				rsp := DestroySandbox(ctx, &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", Sync: !async, KillReason: reason})
				var err error
				if async {
					require.Equal(t, 200, rsp.Ret.RetCode)
					require.Empty(t, p.Events())
					require.NotNil(t, f.pending)
					err = (&task.DestroySandboxTaskHandler{}).HandleTask(f.pending.Ctx, f.pending)
					if scenario == "cleanup-fail" {
						require.Error(t, err)
						require.Empty(t, p.Events())
						f.proxyErr = nil
						err = (&task.DestroySandboxTaskHandler{}).HandleTask(f.pending.Ctx, f.pending)
						require.NoError(t, err)
						require.Equal(t, 2, f.nodeCalls, "cleanup retry must repeat the node operation")
					}
				}
				want := scenario == "success" || scenario == "unknown" || scenario == "timeout" || scenario == "nil" || scenario == "node-missing" || (async && scenario == "cleanup-fail")
				if want {
					body := readUpdateDestroyEvent(t, p)
					data := body["event_data"].(map[string]any)
					if reason == "" {
						reason = "unknown"
					}
					require.Equal(t, reason, data["kill_reason"])
					require.NotContains(t, data, "sandbox_metadata")
					require.NotContains(t, data["execution"].(map[string]any), "vcpu_count")
					require.NotContains(t, data["execution"].(map[string]any), "memory_mb")
					require.Empty(t, body["sandbox_template_id"])
				}
				require.Empty(t, p.Events())
				if async && want {
					require.NoError(t, (&task.DestroySandboxTaskHandler{}).HandleTask(f.pending.Ctx, f.pending))
					readUpdateDestroyEvent(t, p)
					require.Empty(t, p.Events(), "each successful business operation may create a fresh event")
				}
				require.Equal(t, 1, f.specReads)
			})
		}
	}
}
func TestUpdateDestroyRuntimeHTTP(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	r, bodies := webhooktest.Runtime(t, webhook.TypeUpdated, webhook.TypeKilled)
	f := setupDestroyFixture(t)
	SetWebhookPublisher(r.Publisher())
	task.SetWebhookPublisher(r.Publisher())
	defer SetWebhookPublisher(nil)
	defer task.SetWebhookPublisher(nil)
	old := getTimeoutProvider()
	defer SetTimeoutProvider(old)
	SetTimeoutProvider(timeoutFixture{1700000000123, nil})
	require.Equal(t, 200, SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: "sb-destroy", Timeout: 5}).Ret.RetCode)
	require.Equal(t, 200, UpdateNetwork(context.Background(), networkFixture()).Ret.RetCode)
	for _, sync := range []bool{true, false} {
		require.Equal(t, 200, DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", Sync: sync, KillReason: "request"}).Ret.RetCode)
		if !sync {
			require.NoError(t, (&task.DestroySandboxTaskHandler{}).HandleTask(f.pending.Ctx, f.pending))
		}
	}
	counts := map[string]int{}
	for i := 0; i < 4; i++ {
		select {
		case body := <-bodies:
			var event map[string]any
			require.NoError(t, json.Unmarshal(body, &event))
			counts[event["type"].(string)]++
		case <-time.After(10 * time.Second):
			t.Fatal("delivery timeout")
		}
	}
	require.Equal(t, map[string]int{webhook.TypeUpdated: 2, webhook.TypeKilled: 2}, counts)

}
func TestUpdateDestroyNotificationFailureIsolation(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	webhooktest.FaultPublishers(t, func(t *testing.T, p webhook.Publisher) {
		f := setupDestroyFixture(t)
		SetWebhookPublisher(p)
		task.SetWebhookPublisher(p)
		defer SetWebhookPublisher(nil)
		defer task.SetWebhookPublisher(nil)
		old := getTimeoutProvider()
		defer SetTimeoutProvider(old)
		SetTimeoutProvider(timeoutFixture{1700000000123, nil})
		require.Equal(t, 200, SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: "sb-destroy", Timeout: 5}).Ret.RetCode)
		require.Equal(t, 200, UpdateNetwork(context.Background(), networkFixture()).Ret.RetCode)
		for _, sync := range []bool{true, false} {
			require.Equal(t, 200, DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", Sync: sync}).Ret.RetCode)
			if !sync {
				require.NoError(t, (&task.DestroySandboxTaskHandler{}).HandleTask(f.pending.Ctx, f.pending))
			}
		}
		// Both destroy paths purge CubeProxy only after the route is deleted.
		require.Equal(t, []string{"spec-get", "node-network", "spec-put", "spec-get", "node-destroy", "proxy-delete", "proxy-purge", "spec-get", "node-destroy", "proxy-delete", "proxy-purge"}, f.order)
		require.Equal(t, []string{"sb-destroy@127.0.0.1", "sb-destroy@127.0.0.1"}, f.purges)
		require.Equal(t, 3, f.nodeCalls)
		require.Equal(t, 3, f.specReads)
	})
}

func TestDestroyCompletionBarrier(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	for _, async := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "async"}[async], func(t *testing.T) {
			f := setupDestroyFixture(t)
			p := lifecycleBuffer(t)
			task.SetWebhookPublisher(p)
			defer task.SetWebhookPublisher(nil)
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			f.patches.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
				close(entered)
				<-release
				return &cubebox.DestroyCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_Success}}, nil
			})
			req := &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", Sync: !async}
			if async {
				require.Equal(t, 200, DestroySandbox(context.Background(), req).Ret.RetCode)
			}
			go func() {
				defer close(done)
				if async {
					_ = (&task.DestroySandboxTaskHandler{}).HandleTask(f.pending.Ctx, f.pending)
				} else {
					DestroySandbox(context.Background(), req)
				}
			}()
			<-entered
			require.Empty(t, p.Events())
			close(release)
			<-done
			readUpdateDestroyEvent(t, p)
			require.Empty(t, p.Events())
		})
	}
}

func TestProducerFailureBoundaries(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	for _, scenario := range []string{"lock", "enqueue", "node-code", "paused-unproven", "paused-error", "paused-binding-failed", "paused-complete", "hook-warning", "pause-origin", "resume-origin"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupDestroyFixture(t)
			p := lifecycleBuffer(t)
			task.SetWebhookPublisher(p)
			defer task.SetWebhookPublisher(nil)
			ctx := context.Background()
			switch scenario {
			case "lock":
				f.patches.ApplyFunc(sandboxlock.WithLock, func(context.Context, string, sandboxlock.Options, func(context.Context) error) error {
					return sandboxlock.ErrLockNotAcquired
				})
			case "enqueue":
				f.enqueueErr = errors.New("queue")
			case "node-code":
				f.patches.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
					return &cubebox.DestroyCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_TaskStateInvalid}}, nil
				})
				f.patches.ApplyFunc(cubelet.Update, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
					return &cubebox.UpdateCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_TaskStateInvalid}}, nil
				})
			case "paused-unproven", "paused-error", "paused-binding-failed", "paused-complete":
				f.patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) { return nil, pausesnap.ErrNotFound })
				f.patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(_ context.Context, _, _, _ string, _ *pausesnap.Record) (bool, error) {
					if scenario == "paused-error" {
						return true, errors.New("cleanup")
					}
					return true, nil
				})
			case "hook-warning":
				RegisterAfterDestroySandboxSuccessHook(func(context.Context, string) error { return errors.New("warn-only") })
				defer ResetAfterDestroySandboxSuccessHooks()
			case "pause-origin":
				ctx = webhook.WithOrigin(ctx, webhook.OriginPauseTeardown)
			case "resume-origin":
				ctx = webhook.WithOrigin(ctx, webhook.OriginResumeTimeoutRefresh)
			}
			if scenario == "lock" || scenario == "node-code" {
				UpdateNetwork(ctx, networkFixture())
				require.Empty(t, p.Events())
			}
			rsp := DestroySandbox(ctx, &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", Sync: scenario != "enqueue"})
			if scenario == "paused-binding-failed" {
				require.Equal(t, 200, rsp.Ret.RetCode, "binding cleanup remains warn-only")
			}
			if scenario == "paused-complete" || scenario == "paused-unproven" || scenario == "paused-binding-failed" || scenario == "hook-warning" {
				require.Equal(t, 200, rsp.Ret.RetCode)
				readUpdateDestroyEvent(t, p)
			}
			require.Empty(t, p.Events())
		})
	}
}

func TestAsyncPausedWarnOnlyBindingFailurePublishesKilled(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	p := lifecycleBuffer(t)
	task.SetWebhookPublisher(p)
	defer task.SetWebhookPublisher(nil)
	f.patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) { return nil, pausesnap.ErrNotFound })
	f.patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(_ context.Context, _, _, _ string, _ *pausesnap.Record) (bool, error) {
		return true, nil
	})
	require.Equal(t, 200, DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox"}).Ret.RetCode)
	h := &task.DestroySandboxTaskHandler{}
	require.NoError(t, h.HandleTask(f.pending.Ctx, f.pending))
	readUpdateDestroyEvent(t, p)
	require.Empty(t, p.Events())
}
func TestTaskRetryAfterRPCFailure(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	p := lifecycleBuffer(t)
	task.SetWebhookPublisher(p)
	defer task.SetWebhookPublisher(nil)
	require.Equal(t, 200, DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", KillReason: "evicted"}).Ret.RetCode)
	h := &task.DestroySandboxTaskHandler{}
	f.rpcErr = errors.New("uncertain")
	require.Error(t, h.HandleTask(f.pending.Ctx, f.pending))
	require.Empty(t, p.Events())
	f.rpcErr = nil
	require.NoError(t, h.HandleTask(f.pending.Ctx, f.pending))
	require.Equal(t, "evicted", readUpdateDestroyEvent(t, p)["event_data"].(map[string]any)["kill_reason"])
	require.Equal(t, 2, f.nodeCalls)
	require.Empty(t, p.Events())
	// A failed separate operation must not publish success.
	f.patches.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		return &cubebox.DestroyCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_TaskStateInvalid, RetMsg: "not found"}}, nil
	})
	DestroySandbox(context.Background(), &types.DeleteCubeSandboxReq{SandboxID: "sb-destroy", InstanceType: "cubebox", Sync: true})
	require.Empty(t, p.Events())
}

func TestTimeoutNotificationUsesNormalizedIDWithoutChangingResponse(t *testing.T) {
	if webhooktest.Isolated(t) {
		return
	}
	f := setupDestroyFixture(t)
	f.patches.ApplyFunc(ResolveSandboxID, func(context.Context, string) (string, error) { return "canonical-sandbox", nil })
	p := lifecycleBuffer(t)
	old := getTimeoutProvider()
	defer SetTimeoutProvider(old)
	SetTimeoutProvider(timeoutFixture{1700000000123, nil})
	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{SandboxID: "canonical", Timeout: 5})
	require.Equal(t, 200, rsp.Ret.RetCode)
	require.Equal(t, "canonical", rsp.SandboxID, "retain the existing response construction")
	require.Equal(t, "canonical-sandbox", readUpdateDestroyEvent(t, p)["sandbox_id"])
	require.Zero(t, f.nodeCalls)
	require.Zero(t, f.specReads)
}
