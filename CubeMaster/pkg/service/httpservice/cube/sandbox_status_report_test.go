// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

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
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	nodecode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type chainIdlePolicy struct{ sandbox.TimeoutProvider }

func (chainIdlePolicy) LookupIdlePolicies(_ context.Context, ids []string) (map[string]sandbox.IdlePolicy, error) {
	out := make(map[string]sandbox.IdlePolicy, len(ids))
	for _, id := range ids {
		out[id] = sandbox.IdlePolicy{SandboxID: id, PolicyID: "policy", TimeoutSeconds: 5, OnTimeout: "kill", InstanceType: "cubebox"}
	}
	return out, nil
}

func TestIdleCandidateAuthorizationRoundTrip(t *testing.T) {
	r := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("idle-test", &config.RedisConf{Nodes: r.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return pool })
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubeproxy.PurgeRouteCache, func(context.Context, string, string) error { return nil })
	pausesnap.Init(webhooktest.SnapshotDB(t))
	t.Cleanup(func() { pausesnap.Init(nil) })
	sandbox.SetTimeoutProvider(chainIdlePolicy{})
	t.Cleanup(func() { sandbox.SetTimeoutProvider(nil) })
	e := gin.New()
	RegisterInternalSandboxStatusRoutes(e.Group(""))
	post := func(path string, c sandbox.IdleCandidate) *httptest.ResponseRecorder {
		body, err := json.Marshal(c)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/"+path, bytes.NewReader(body))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	calls := 0
	patches.ApplyFunc(cubelet.Update, func(_ context.Context, ep string, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
		calls++
		require.Equal(t, cubebox.UpdateActionIdleDestroy, req.Annotations[constants.CubeAnnotationsUpdateAction])
		require.Equal(t, "policy", req.Annotations["cube.master.idle.policy_id"])
		require.Equal(t, "n", req.Annotations["cube.master.idle.node_id"])
		require.Equal(t, "127.0.0.1", ep)
		require.Equal(t, "timeout", req.GetAnnotations()[constants.CubeAnnotationsKillReason])
		if calls == 1 {
			return nil, errors.New("transient destroy error")
		}
		return &cubebox.UpdateCubeSandboxResponse{RequestID: req.RequestID, Ret: &nodecode.Ret{RetCode: nodecode.ErrorCode_Success}}, nil
	})
	c := sandbox.IdleCandidate{SandboxID: "s", PolicyID: "policy", NodeID: "n"}
	route := rediskey.SandboxProxy(c.SandboxID)
	r.HSet(route, "HostID", "n", "HostIP", "192.0.2.10", "SandboxIP", "192.0.2.11")
	r.HSet(rediskey.NodeEndpoint(), "n", "127.0.0.1")
	stale := c
	stale.PolicyID = "old"
	staleRec := post("candidates", stale)
	require.Equal(t, http.StatusConflict, staleRec.Code)
	require.JSONEq(t, `{"sandbox_id":"s","policy_id":"policy","timeout_seconds":5}`, staleRec.Body.String(), "409 must return latest policy without on_timeout")
	require.Zero(t, calls)
	require.Equal(t, http.StatusServiceUnavailable, post("candidates", c).Code)
	require.True(t, r.Exists(route), "failed Destroy must not release route")
	require.Equal(t, http.StatusOK, post("candidates", c).Code)
	require.False(t, r.Exists(route))
	require.Equal(t, 2, calls)

	// Once a node has confirmed destruction its dialable route must stay
	// removed, even if Master cannot finish its metadata cleanup.
	c.SandboxID = "cleanup-error"
	route = rediskey.SandboxProxy(c.SandboxID)
	r.HSet(route, "HostID", "n", "SandboxIP", "192.0.2.12")
	sandbox.RegisterAfterDestroySandboxSuccessHook(func(_ context.Context, id string) error {
		if id == c.SandboxID {
			return errors.New("policy cleanup failed")
		}
		return nil
	})
	t.Cleanup(sandbox.ResetAfterDestroySandboxSuccessHooks)
	require.Equal(t, http.StatusServiceUnavailable, post("candidates", c).Code)
	require.False(t, r.Exists(route))
	require.Equal(t, http.StatusNotFound, post("candidates", c).Code)
	require.Equal(t, 3, calls, "retry cannot dispatch another delete without the route")
}

func TestIdleCandidatePauseBranchAndExitedDefer(t *testing.T) {
	r := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("idle-pause-test", &config.RedisConf{Nodes: r.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	pausesnap.Init(webhooktest.SnapshotDB(t))
	t.Cleanup(func() { pausesnap.Init(nil) })

	sandbox.SetTimeoutProvider(autoResumeIdlePolicy{})
	t.Cleanup(func() { sandbox.SetTimeoutProvider(nil) })

	route := rediskey.SandboxProxy("sb-pause")
	r.HSet(route, "HostID", "n", "HostIP", "192.0.2.10", "SandboxIP", "192.0.2.11")
	r.HSet(rediskey.NodeEndpoint(), "n", "127.0.0.1")

	pauseCalls := 0
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return pool })
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		if req.GetAnnotations()[constants.CubeAnnotationsUpdateAction] == cubebox.UpdateActionIdlePause {
			pauseCalls++
			return &cubebox.UpdateCubeSandboxResponse{
				RequestID: req.RequestID,
				Ret:       &nodecode.Ret{RetCode: nodecode.ErrorCode_Success},
			}, nil
		}
		return &cubebox.UpdateCubeSandboxResponse{Ret: &nodecode.Ret{RetCode: nodecode.ErrorCode_Success}}, nil
	})
	patches.ApplyFunc(cubeproxy.PurgeRouteCache, func(context.Context, string, string) error { return nil })

	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(prev)
	defer provider.Shutdown(context.Background())
	ctx, root := telemetry.Start(context.Background(), "test.idle")
	defer root.End()

	// Exited sandbox with on_timeout=pause is deferred without calling pause.
	engine := gin.New()
	RegisterInternalSandboxStatusRoutes(engine.Group(""))
	body, err := json.Marshal(sandbox.IdleCandidate{SandboxID: "sb-pause", NodeID: "n", PolicyID: "policy", Exited: true})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/v1/idle/candidates", bytes.NewReader(body)))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	ended := rec.Ended()
	require.Len(t, ended, 2)
	require.Equal(t, telemetry.SpanIdleEvaluate, ended[0].Name())
	require.Equal(t, "POST /internal/v1/idle/candidates", ended[1].Name())
	require.Equal(t, codes.Unset, ended[0].Status().Code)
	require.Equal(t, codes.Unset, ended[1].Status().Code)
	require.Zero(t, pauseCalls)

	// Running sandbox with on_timeout=pause dispatches pause and completes.
	code, _ := sandbox.ProcessIdleCandidate(ctx, sandbox.IdleCandidate{
		SandboxID: "sb-pause", NodeID: "n", PolicyID: "policy",
	})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, 1, pauseCalls)

	var pauseID string
	var stages []sdktrace.ReadOnlySpan
	for _, span := range rec.Ended() {
		switch span.Name() {
		case telemetry.SpanIdlePause:
			require.Empty(t, pauseID, "only the running sandbox should attempt pause")
			pauseID = span.SpanContext().SpanID().String()
		case telemetry.SpanSandboxPausePrepare, telemetry.SpanSandboxPauseRuntime, telemetry.SpanSandboxPauseFinalize:
			stages = append(stages, span)
		}
	}
	require.NotEmpty(t, pauseID)
	var names []string
	for _, stage := range stages {
		require.Equal(t, pauseID, stage.Parent().SpanID().String())
		names = append(names, stage.Name())
	}
	require.Equal(t, []string{telemetry.SpanSandboxPausePrepare, telemetry.SpanSandboxPauseRuntime, telemetry.SpanSandboxPauseFinalize}, names)
}

func TestIdleNodeRoutesRejectMissingNodeID(t *testing.T) {
	e := gin.New()
	RegisterInternalSandboxStatusRoutes(e.Group(""))
	for _, tc := range []struct{ path, body string }{
		{"policies", `{"sandbox_ids":["s"]}`},
		{"candidates", `{"sandbox_id":"s","policy_id":"p"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/"+tc.path, strings.NewReader(tc.body))
		r := httptest.NewRecorder()
		e.ServeHTTP(r, req)
		require.Equal(t, http.StatusBadRequest, r.Code, tc.path)
	}
}

const wakeParent = "00-0123456789abcdef0123456789abcdef-1234567890abcdef-01"

func TestIdleWakeRequiresSampledParent(t *testing.T) {
	rec, flush := installTestTracer(t)
	for _, values := range [][]string{nil, {"invalid"}, {wakeParent, wakeParent}, {strings.TrimSuffix(wakeParent, "01") + "00"}} {
		_, finish := traceIdleWake(t.Context(), http.Header{"Traceparent": values}, "s")
		finish(http.StatusOK)
	}
	flush()
	require.Empty(t, rec.snapshot())
}

func TestIdleWakeTraceFailure(t *testing.T) {
	rec, flush := installTestTracer(t)
	_, finish := traceIdleWake(t.Context(), http.Header{"Traceparent": {wakeParent}}, "s")
	finish(http.StatusServiceUnavailable)
	flush()
	spans := rec.snapshot()
	require.Len(t, spans, 1)
	require.Equal(t, "Error", spans[0].Status().Code.String())
}

func TestIdleWakeTrafficHeaders(t *testing.T) {
	r := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("wake-test", &config.RedisConf{Nodes: r.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patches := gomonkey.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return pool })
	defer patches.Reset()
	db := webhooktest.SnapshotDB(t)
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	// The concurrent-resume path returns OK for an already dialable route,
	// but still has to verify traffic access before it can acknowledge it.
	r.HSet(rediskey.SandboxProxy("s"), "HostID", "n", "SandboxIP", "192.0.2.10", "AllowPublicTraffic", "false", "TrafficAccessToken", "traffic")
	e := gin.New()
	RegisterInternalSandboxStatusRoutes(e.Group(""))
	for _, tc := range []struct {
		name, e2b, native, xNative string
		status                     int
	}{
		{"native", "", "traffic", "", 200},
		{"e2b", "traffic", "", "", 200},
		{"e2b-first", "invalid", "traffic", "", 403},
		{"ignore-x-alias", "", "", "traffic", 403},
		{"missing-traffic-token", "", "", "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/wake", strings.NewReader(`{"sandbox_id":"s"}`))
			for k, v := range map[string]string{"E2B-Traffic-Access-Token": tc.e2b, "Cube-Traffic-Access-Token": tc.native, "X-Cube-Traffic-Access-Token": tc.xNative} {
				if v != "" {
					req.Header.Set(k, v)
				}
			}
			rec, flush := installTestTracer(t)
			req.Header.Set("traceparent", wakeParent)
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code)
			flush()
			spans := rec.snapshot()
			require.Len(t, spans, 1, "a running sandbox or rejected request must not start resume stages")
			require.Equal(t, "POST /internal/v1/idle/wake", spans[0].Name())
			require.Equal(t, "1234567890abcdef", spans[0].Parent().SpanID().String())
			attrs := map[string]any{}
			for _, kv := range spans[0].Attributes() {
				attrs[string(kv.Key)] = kv.Value.AsInterface()
			}
			require.Equal(t, int64(tc.status), attrs["http.response.status_code"])
			require.Equal(t, "s", attrs["cube.sandbox_id"])
		})
	}

	t.Run("missing-route", func(t *testing.T) {
		wake := func() int {
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/wake", strings.NewReader(`{"sandbox_id":"missing"}`))
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			return w.Code
		}
		specErr := error(sandboxspec.ErrSandboxSpecNotFound)
		specReads := 0
		patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
			specReads++
			return nil, specErr
		})
		require.Equal(t, http.StatusBadGateway, wake(), "absent route and binding mean not running")
		require.Zero(t, specReads)
		require.NoError(t, db.Create(&models.PauseSnapshotRecord{SandboxID: "missing", SnapshotID: "snap", NodeID: "n", Status: pausesnap.StatusReady}).Error)
		require.Equal(t, http.StatusForbidden, wake(), "a READY snapshot is not proof of public access")
		specErr = errors.New("spec DB unavailable")
		require.Equal(t, http.StatusServiceUnavailable, wake())
		pausesnap.Init(nil)
		require.Equal(t, http.StatusServiceUnavailable, wake(), "snapshot store failure is not absence")
		r.SetError("ERR unavailable")
		require.Equal(t, http.StatusServiceUnavailable, wake(), "Redis failure is not absence")
	})

	t.Run("nonexistent-id-skips-lock-and-db", func(t *testing.T) {
		r.SetError("")
		sandbox.SetTimeoutProvider(emptyIdlePolicyProvider{})
		t.Cleanup(func() { sandbox.SetTimeoutProvider(nil) })
		dbCalls := 0
		p := gomonkey.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
			dbCalls++
			return nil, pausesnap.ErrNotFound
		})
		defer p.Reset()
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/wake", strings.NewReader(`{"sandbox_id":"deadbeefdeadbeefdeadbeefdeadbeef"}`))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadGateway, w.Code)
		require.Zero(t, dbCalls, "nonexistent ID with no Redis route or policy must not query MySQL")
	})

	t.Run("wake-reconciles-interrupted-resuming", func(t *testing.T) {
		r.SetError("")
		pausesnap.Init(db)
		const sbID = "sb-wake-resuming"
		r.HSet(rediskey.SandboxProxy(sbID), "HostID", "n", "AllowPublicTraffic", "true")
		require.NoError(t, db.Create(&models.PauseSnapshotRecord{SandboxID: sbID, SnapshotID: "snap-w", NodeID: "n", NodeIP: "127.0.0.1", Status: pausesnap.StatusReady, Backend: "xfs"}).Error)
		_, err := pausesnap.BeginResume(t.Context(), sbID, "snap-w", "n", "127.0.0.1", "req-wake-1")
		require.NoError(t, err)
		sandbox.SetTimeoutProvider(autoResumeIdlePolicy{})
		t.Cleanup(func() { sandbox.SetTimeoutProvider(nil) })

		p := gomonkey.NewPatches()
		defer p.Reset()
		p.ApplyFuncReturn(cubelet.GetCubeletAddr, "unused")
		// Simulate target already running the interrupted attempt with route ready on retry.
		p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         sbID,
				Labels:     map[string]string{"cube.master.resume.request_id": "req-wake-1", "cube.cubelet.sandbox_ip": "10.30.0.99"},
				Containers: []*cubebox.Container{{Id: sbID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
			}}}, nil
		})
		p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
		p.ApplyFunc(cubelet.CleanupTemplate, func(context.Context, string, *cubebox.CleanupTemplateRequest) (*cubebox.CleanupTemplateResponse, error) {
			return &cubebox.CleanupTemplateResponse{Ret: &nodecode.Ret{RetCode: nodecode.ErrorCode_Success}}, nil
		})

		req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/wake", strings.NewReader(`{"sandbox_id":"`+sbID+`"}`))
		rec, flush := installTestTracer(t)
		req.Header.Set("traceparent", wakeParent)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		flush()
		var wakeID, prepareParent string
		for _, span := range rec.snapshot() {
			switch span.Name() {
			case "POST /internal/v1/idle/wake":
				wakeID = span.SpanContext().SpanID().String()
				require.Equal(t, "0123456789abcdef0123456789abcdef", span.SpanContext().TraceID().String())
			case "cubemaster.sandbox.resume.prepare":
				prepareParent = span.Parent().SpanID().String()
			}
		}
		require.NotEmpty(t, wakeID)
		require.Equal(t, wakeID, prepareParent)
		_, err = pausesnap.GetBySandbox(t.Context(), sbID)
		require.ErrorIs(t, err, pausesnap.ErrNotFound, "interrupted RESUMING binding must be finalized by Wake")
	})
}

type autoResumeIdlePolicy struct{ sandbox.TimeoutProvider }

func (autoResumeIdlePolicy) LookupDeadlines(_ context.Context, ids []string) (map[string]sandbox.DeadlineInfo, error) {
	secs := 60
	out := make(map[string]sandbox.DeadlineInfo, len(ids))
	for _, id := range ids {
		out[id] = sandbox.DeadlineInfo{Found: true, TimeoutSeconds: &secs}
	}
	return out, nil
}
func (autoResumeIdlePolicy) LookupIdlePolicies(_ context.Context, ids []string) (map[string]sandbox.IdlePolicy, error) {
	out := make(map[string]sandbox.IdlePolicy, len(ids))
	for _, id := range ids {
		out[id] = sandbox.IdlePolicy{SandboxID: id, PolicyID: "policy", TimeoutSeconds: 60, OnTimeout: "pause", AutoResume: true, InstanceType: "cubebox"}
	}
	return out, nil
}
func (autoResumeIdlePolicy) RefreshTimeout(context.Context, string, int) (int64, error) {
	return time.Now().Add(time.Minute).UnixMilli(), nil
}

type emptyIdlePolicyProvider struct{ sandbox.TimeoutProvider }

func (emptyIdlePolicyProvider) LookupDeadlines(context.Context, []string) (map[string]sandbox.DeadlineInfo, error) {
	return map[string]sandbox.DeadlineInfo{}, nil
}

func (emptyIdlePolicyProvider) LookupIdlePolicies(context.Context, []string) (map[string]sandbox.IdlePolicy, error) {
	return map[string]sandbox.IdlePolicy{}, nil
}

func TestSandboxStatusBatchSeq(t *testing.T) {
	gin.SetMode(gin.TestMode)
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(&models.SandboxStatus{}))
	require.NoError(t, sandboxstatus.Init(client))

	engine := gin.New()
	RegisterInternalSandboxStatusRoutes(engine.Group(""))

	body := `{"host_id":"host-a","items":[{"sandbox_id":"sb-1","restart_state":"BackOff","restart_policy":"RESTART_POLICY_ON_FAILURE","status_seq":2,"restart_count":1}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-status:batch", bytes.NewReader([]byte(body)))
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got, err := sandboxstatus.Get(context.Background(), "sb-1")
	require.NoError(t, err)
	require.Equal(t, "host-a", got.HostID)
	require.Equal(t, "BackOff", got.RestartState)
	require.Equal(t, int64(2), got.StatusSeq)

	stale := `{"items":[{"sandbox_id":"sb-1","host_id":"host-stale","restart_state":"Running","status_seq":1}]}`
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-status:batch", bytes.NewReader([]byte(stale)))
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	got, err = sandboxstatus.Get(context.Background(), "sb-1")
	require.NoError(t, err)
	require.Equal(t, "BackOff", got.RestartState)

	require.NoError(t, sandboxstatus.SoftDelete(context.Background(), "sb-1"))
	late := `{"items":[{"sandbox_id":"sb-1","restart_state":"Running","status_seq":9}]}`
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-status:batch", bytes.NewReader([]byte(late)))
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	_, err = sandboxstatus.Get(context.Background(), "sb-1")
	require.ErrorIs(t, err, sandboxstatus.ErrNotFound)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &parsed))
}

func TestSandboxStatusBatchRejectsMalformedWithoutFailingBatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(&models.SandboxStatus{}))
	require.NoError(t, sandboxstatus.Init(client))
	engine := gin.New()
	RegisterInternalSandboxStatusRoutes(engine.Group(""))
	body := `{"items":[{"sandbox_id":"","status_seq":1},{"sandbox_id":"sb-ok","status_seq":1,"restart_state":"Running"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-status:batch", bytes.NewReader([]byte(body)))
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, err = sandboxstatus.Get(context.Background(), "sb-ok")
	require.NoError(t, err)
}

func TestSandboxStatusBatchRefreshesRouteAndRetriesSameSeq(t *testing.T) {
	gin.SetMode(gin.TestMode)
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(&models.SandboxStatus{}))
	require.NoError(t, sandboxstatus.Init(client))

	origRefresh := refreshRestartedProxyRouteFn
	t.Cleanup(func() { refreshRestartedProxyRouteFn = origRefresh })

	var calls int
	var failNext bool
	var gotID, gotHost, gotIP string
	var gotPorts map[string]string
	refreshRestartedProxyRouteFn = func(_ context.Context, id, host, ip string, ports map[string]string) error {
		calls++
		gotID, gotHost, gotIP, gotPorts = id, host, ip, ports
		if failNext {
			return errors.New("redis blip")
		}
		return nil
	}

	engine := gin.New()
	RegisterInternalSandboxStatusRoutes(engine.Group(""))

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-status:batch", bytes.NewReader([]byte(body)))
		engine.ServeHTTP(rec, req)
		return rec
	}

	// Non-Running state never refreshes route.
	rec := post(`{"host_id":"host-a","items":[{"sandbox_id":"sb-r","restart_state":"BackOff","status_seq":1,"sandbox_ip":"172.16.0.1"}]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 0, calls)

	// Running report hits transient Redis error -> batch returns 500 even though status_seq=2 landed.
	failNext = true
	runningBody := `{"host_id":"host-a","items":[{"sandbox_id":"sb-r","restart_state":"Running","status_seq":2,"sandbox_ip":"172.16.0.2","container_to_host_ports":{"49983":"20002"}}]}`
	rec = post(runningBody)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, 1, calls)

	// Retry of the exact same status_seq=2 (applied=false) still refreshes and returns 200.
	failNext = false
	rec = post(runningBody)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 2, calls)
	require.Equal(t, "sb-r", gotID)
	require.Equal(t, "host-a", gotHost)
	require.Equal(t, "172.16.0.2", gotIP)
	require.Equal(t, map[string]string{"49983": "20002"}, gotPorts)

	// Stale seq or different host must NOT trigger route refresh.
	rec = post(`{"host_id":"host-a","items":[{"sandbox_id":"sb-r","restart_state":"Running","status_seq":1,"sandbox_ip":"172.16.0.9"}]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 2, calls)

	rec = post(`{"host_id":"host-other","items":[{"sandbox_id":"sb-r","restart_state":"Running","status_seq":3,"sandbox_ip":"172.16.0.9"}]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 2, calls)

	// Soft-deleted tombstone must return 200 and skip route refresh.
	require.NoError(t, sandboxstatus.SoftDelete(context.Background(), "sb-r"))
	rec = post(`{"host_id":"host-a","items":[{"sandbox_id":"sb-r","restart_state":"Running","status_seq":5,"sandbox_ip":"172.16.0.9"}]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 2, calls)
}

func TestIdleCandidateRejectionPreservesRunningSandbox(t *testing.T) {
	for _, action := range []string{"kill", "pause"} {
		for _, reason := range []string{"active", "old-node", "ambiguous", "nil-response", "nil-ret"} {
			t.Run(action+"/"+reason, func(t *testing.T) {
				r := miniredis.RunT(t)
				pool := wrapredis.GetRedisConnPoolWrap("idle-reject", &config.RedisConf{Nodes: r.Addr(), MaxActive: 4, MaxRetry: 1})
				defer pool.RedisConnPool.Close()
				p := gomonkey.NewPatches()
				defer p.Reset()
				p.ApplyFuncReturn(wrapredis.GetRedis, pool)
				p.ApplyFunc(cubelet.GetCubeletAddr, func(s string) string { return s })
				pausesnap.Init(webhooktest.SnapshotDB(t))
				defer pausesnap.Init(nil)
				if action == "kill" {
					sandbox.SetTimeoutProvider(chainIdlePolicy{})
				} else {
					sandbox.SetTimeoutProvider(autoResumeIdlePolicy{})
				}
				defer sandbox.SetTimeoutProvider(nil)
				id := "idle-rejection"
				route := rediskey.SandboxProxy(id)
				r.HSet(route, "HostID", "n", "HostIP", "127.0.0.1", "SandboxIP", "192.0.2.1")
				r.HSet(rediskey.NodeEndpoint(), "n", "127.0.0.1")
				calls := 0
				reject := func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
					calls++
					require.Equal(t, "policy", req.Annotations["cube.master.idle.policy_id"])
					require.Equal(t, "n", req.Annotations["cube.master.idle.node_id"])
					expected := cubebox.UpdateActionIdleDestroy
					if action == "pause" {
						expected = cubebox.UpdateActionIdlePause
					}
					require.Equal(t, expected, req.Annotations[constants.CubeAnnotationsUpdateAction])
					if reason == "nil-response" {
						return nil, nil
					}
					if reason == "nil-ret" {
						return &cubebox.UpdateCubeSandboxResponse{}, nil
					}
					if reason == "ambiguous" {
						return nil, context.DeadlineExceeded
					}
					res := &cubebox.UpdateCubeSandboxResponse{Ret: &nodecode.Ret{RetCode: nodecode.ErrorCode_PreConditionFailed, RetMsg: "sandbox became active"}, ExtInfo: map[string][]byte{cubebox.ExtIdleActionNotStarted: []byte("1")}}
					if reason == "old-node" {
						res.Ret.RetCode = nodecode.ErrorCode_InvalidParamFormat
						res.Ret.RetMsg = "invalid update action"
						res.ExtInfo = nil
					}
					return res, nil
				}
				p.ApplyFunc(cubelet.Update, reject)
				p.ApplyFunc(cubelet.UpdateWithTimeout, func(ctx context.Context, ep string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
					return reject(ctx, ep, req)
				})
				purges := 0
				p.ApplyFunc(cubeproxy.PurgeRouteCache, func(context.Context, string, string) error { purges++; return nil })
				c := sandbox.IdleCandidate{SandboxID: id, NodeID: "n", PolicyID: "policy"}
				status, _ := sandbox.ProcessIdleCandidate(context.Background(), c)
				require.Equal(t, http.StatusServiceUnavailable, status)
				require.True(t, r.Exists(route))
				require.Zero(t, purges)
				require.Equal(t, 1, calls)
				if action == "pause" {
					_, err := pausesnap.GetBySandbox(context.Background(), id)
					if reason == "ambiguous" || reason == "nil-response" || reason == "nil-ret" {
						require.NoError(t, err)
					} else {
						require.ErrorIs(t, err, pausesnap.ErrNotFound)
						status, _ = sandbox.ProcessIdleCandidate(context.Background(), c)
						require.Equal(t, http.StatusServiceUnavailable, status)
						require.Equal(t, 2, calls, "a rejected candidate must not leave a binding blocking retries")
					}
				}
			})
		}
	}
}
