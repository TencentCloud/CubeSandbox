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
	t.Setenv("CUBE_IDLE_NODE_TOKENS", `{"n":"node-token"}`)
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
		req.Header.Set("Authorization", "Bearer node-token")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	badReceipt := true
	calls := 0
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, ep string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		calls++
		require.Equal(t, "127.0.0.1", ep)
		a := req.GetAnnotations()
		require.Equal(t, "idle_delete_running", a[constants.CubeAnnotationsUpdateAction])
		require.Equal(t, "n", a["cube.master.idle.node_id"])
		require.Equal(t, "policy", a["cube.master.idle.policy_id"])
		require.Equal(t, "17", a["cube.master.idle.ifindex"])
		if calls == 1 {
			return nil, nil
		}
		activity := a["cube.master.idle.ifindex"]
		if badReceipt {
			activity = "old-binding"
		}
		receiptID := req.RequestID
		if calls == 3 {
			receiptID = "earlier-operation"
		}
		return &cubebox.UpdateCubeSandboxResponse{RequestID: receiptID, Ret: &nodecode.Ret{RetCode: nodecode.ErrorCode_Success}, ExtInfo: map[string][]byte{"cube.master.idle.policy_id": []byte(a["cube.master.idle.policy_id"]), "cube.master.idle.ifindex": []byte(activity)}}, nil
	})
	c := sandbox.IdleCandidate{SandboxID: "s", PolicyID: "policy", NodeID: "n", Ifindex: "17"}
	route := rediskey.SandboxProxy(c.SandboxID)
	r.HSet(route, "HostID", "n", "HostIP", "192.0.2.10", "SandboxIP", "192.0.2.11")
	r.HSet(rediskey.NodeEndpoint(), "n", "127.0.0.1")
	stale := c
	stale.PolicyID = "old"
	require.Equal(t, http.StatusConflict, post("candidates", stale).Code)
	require.Zero(t, calls)
	require.Equal(t, http.StatusServiceUnavailable, post("candidates", c).Code)
	require.True(t, r.Exists(route), "an empty response cannot confirm conditional deletion")
	require.Equal(t, http.StatusServiceUnavailable, post("candidates", c).Code)
	require.True(t, r.Exists(route), "an incorrect node receipt cannot release a route")
	badReceipt = false
	require.Equal(t, http.StatusServiceUnavailable, post("candidates", c).Code)
	require.True(t, r.Exists(route), "receipt for another request cannot release a route")
	require.Equal(t, http.StatusOK, post("candidates", c).Code)
	require.False(t, r.Exists(route))
	require.Equal(t, 4, calls)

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
	require.Equal(t, http.StatusConflict, post("candidates", c).Code)
	require.Equal(t, 5, calls, "retry cannot dispatch another delete without the route")
}

func TestIdleRoutesFailClosedWithoutCredentials(t *testing.T) {
	t.Setenv("CUBE_IDLE_NODE_TOKENS", "")
	t.Setenv("CUBE_IDLE_PROXY_TOKEN", "")
	e := gin.New()
	RegisterInternalSandboxStatusRoutes(e.Group(""))
	for _, tc := range []struct{ path, body string }{
		{"policies", `{"node_id":"n","sandbox_ids":["s"]}`},
		{"candidates", `{"node_id":"n","sandbox_id":"s","policy_id":"p","ifindex":"1"}`},
		{"wake", `{"sandbox_id":"s"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/"+tc.path, strings.NewReader(tc.body))
		r := httptest.NewRecorder()
		e.ServeHTTP(r, req)
		require.Equal(t, http.StatusForbidden, r.Code, tc.path)
	}
}

func TestIdleRoutesRejectForeignCredential(t *testing.T) {
	t.Setenv("CUBE_IDLE_NODE_TOKENS", `{"a":"token-a","b":"token-b"}`)
	t.Setenv("CUBE_IDLE_PROXY_TOKEN", "proxy-token")
	e := gin.New()
	RegisterInternalSandboxStatusRoutes(e.Group(""))
	for _, tc := range []struct{ path, body, token string }{
		{"policies", `{"node_id":"b","sandbox_ids":["s"]}`, "token-a"},
		{"candidates", `{"node_id":"b","sandbox_id":"s","policy_id":"p","ifindex":"1"}`, "token-a"},
		{"wake", `{"sandbox_id":"s"}`, "token-a"},
		{"policies", `{"node_id":"a","sandbox_ids":["s"]}`, "proxy-token"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		r := httptest.NewRecorder()
		e.ServeHTTP(r, req)
		require.Equal(t, http.StatusForbidden, r.Code, tc.path)
	}
}

func TestIdleWakeTrafficHeaders(t *testing.T) {
	t.Setenv("CUBE_IDLE_PROXY_TOKEN", "proxy")
	r := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("wake-test", &config.RedisConf{Nodes: r.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patches := gomonkey.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return pool })
	defer patches.Reset()
	db := webhooktest.SnapshotDB(t)
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	// The concurrent-resume path returns OK for an already dialable route,
	// but still has to verify both credentials before it can acknowledge it.
	r.HSet(rediskey.SandboxProxy("s"), "HostID", "n", "SandboxIP", "192.0.2.10", "AllowPublicTraffic", "false", "TrafficAccessToken", "traffic")
	e := gin.New()
	RegisterInternalSandboxStatusRoutes(e.Group(""))
	for _, tc := range []struct {
		name, bearer, e2b, native, xNative string
		status                             int
	}{
		{"native", "proxy", "", "traffic", "", 200},
		{"e2b", "proxy", "traffic", "", "", 200},
		{"e2b-first", "proxy", "invalid", "traffic", "", 403},
		{"ignore-x-alias", "proxy", "", "", "traffic", 403},
		{"traffic-not-bearer", "traffic", "", "traffic", "", 403},
		{"bearer-not-traffic", "proxy", "", "", "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/wake", strings.NewReader(`{"sandbox_id":"s"}`))
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
			for k, v := range map[string]string{"E2B-Traffic-Access-Token": tc.e2b, "Cube-Traffic-Access-Token": tc.native, "X-Cube-Traffic-Access-Token": tc.xNative} {
				if v != "" {
					req.Header.Set(k, v)
				}
			}
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code)
		})
	}

	t.Run("missing-route", func(t *testing.T) {
		wake := func() int {
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/idle/wake", strings.NewReader(`{"sandbox_id":"missing"}`))
			req.Header.Set("Authorization", "Bearer proxy")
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
		req.Header.Set("Authorization", "Bearer proxy")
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
		req.Header.Set("Authorization", "Bearer proxy")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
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
