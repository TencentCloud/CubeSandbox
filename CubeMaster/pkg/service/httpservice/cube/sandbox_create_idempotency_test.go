// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/bufferqueue"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/createoperation"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/migrate"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestKeyedCreateReplaysLostResponse(t *testing.T) {
	openCreateOperationTestDB(t)
	checkKeyedCreateReplay(t, "request-123")
}

func checkKeyedCreateReplay(t *testing.T, key string) {
	creates := 0
	var dispatchErr error
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		creates++
		operation := createoperation.FromContext(ctx)
		dispatchErr = operation.Dispatch(ctx, "node-a", "10.0.0.1")
		if dispatchErr != nil {
			return &types.CreateCubeSandboxRes{
				RequestID: req.RequestID,
				Ret:       &types.Ret{RetCode: createoperation.Unavailable, RetMsg: dispatchErr.Error()},
			}
		}
		response := createTestSuccess(req, operation)
		response.ExtInfo = map[string]string{constants.CubeAnnotationAppSnapshotTemplateAlias: "template-🌱"}
		return response
	})
	first, retry := keyedCreateRouter(), keyedCreateRouter()
	completed := make(chan *httptest.ResponseRecorder, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(CubeLog.WithRequestTrace(r.Context(), &CubeLog.RequestTrace{}))
		response := httptest.NewRecorder()
		first.ServeHTTP(response, r)
		completed <- response
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()
	initial := keyedCreateRequest("request-one", "template-a", key)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+initial.URL.Path, initial.Body)
	require.NoError(t, err)
	request.Header = initial.Header
	_, err = server.Client().Do(request)
	require.Error(t, err, "client must lose the response")
	var recorded *httptest.ResponseRecorder
	select {
	case recorded = <-completed:
		require.NoError(t, dispatchErr)
	case <-ctx.Done():
		t.Fatal("original create did not finish before the test deadline")
	}
	lost := decodeKeyedCreate(t, recorded)
	require.NotEmpty(t, lost.SandboxID)
	replayed := sendKeyedCreate(t, retry, keyedCreateRequest("request-two", "template-a", key))
	require.Equal(t, lost.SandboxID, replayed.SandboxID)
	require.Equal(t, "request-one", replayed.RequestID)
	require.Equal(t, "template-🌱", replayed.ExtInfo[constants.CubeAnnotationAppSnapshotTemplateAlias])
	require.Equal(t, 1, creates)
}

func TestKeyedCreateRealDatabases(t *testing.T) {
	for _, dialect := range []struct {
		name string
		env  string
		open func(string) gorm.Dialector
	}{
		{"mysql", "CUBE_TEST_CREATE_MYSQL_DSN", mysql.Open},
		{"postgres", "CUBE_TEST_CREATE_POSTGRES_DSN", postgres.Open},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			dsn := os.Getenv(dialect.env)
			if dsn == "" {
				t.Skip("set " + dialect.env + " to a disposable database")
			}
			open := func() *gorm.DB {
				db, err := gorm.Open(dialect.open(dsn), &gorm.Config{QueryFields: dialect.name == "postgres"})
				require.NoError(t, err)
				conn, err := db.DB()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, conn.Close()) })
				return db
			}
			first, second := open(), open()
			conn, err := first.DB()
			require.NoError(t, err)
			require.NoError(t, migrate.Run(context.Background(), conn, dialect.name, nil))
			if dialect.name == "mysql" {
				var charset string
				err := conn.QueryRow(`SELECT CHARACTER_SET_NAME FROM information_schema.COLUMNS
					WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'sandbox_create_operation' AND COLUMN_NAME = 'result'`).Scan(&charset)
				require.NoError(t, err)
				require.Equal(t, "utf8mb4", charset)
			}
			var calls atomic.Int32
			old := createOperationDB
			t.Cleanup(func() { createOperationDB = old })
			createOperationDB = func() *gorm.DB {
				if calls.Add(1)%2 == 1 {
					return first
				}
				return second
			}
			checkKeyedCreateReplay(t, fmt.Sprintf("sql-%d", time.Now().UnixNano()))
			checkKeyedCreateConcurrency(t, fmt.Sprintf("race-%d", time.Now().UnixNano()))
		})
	}
}

func TestKeyedCreateConcurrentAndConflicting(t *testing.T) {
	openCreateOperationTestDB(t)
	checkKeyedCreateConcurrency(t, "request-123")
}

func checkKeyedCreateConcurrency(t *testing.T, key string) {
	dispatched, release := make(chan struct{}), make(chan struct{})
	var creates atomic.Int32
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		operation := createoperation.FromContext(ctx)
		if err := operation.Dispatch(ctx, "node-a", "10.0.0.1"); err != nil {
			t.Errorf("dispatch: %v", err)
			return &types.CreateCubeSandboxRes{}
		}
		if creates.Add(1) == 1 {
			close(dispatched)
			<-release
		}
		return createTestSuccess(req, operation)
	})
	first, retry := keyedCreateRouter(), keyedCreateRouter()
	firstResponse := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		first.ServeHTTP(firstResponse, keyedCreateRequest("original", "template-a", key))
	}()
	select {
	case <-dispatched:
	case <-done:
		t.Fatalf("original finished before dispatch: %s", firstResponse.Body.String())
	}
	defer func() { close(release); <-done }()
	progress := sendKeyedCreate(t, retry, keyedCreateRequest("retry", "template-a", key))
	require.Equal(t, createoperation.InProgress, progress.Ret.RetCode)
	conflict := sendKeyedCreate(t, retry, keyedCreateRequest("retry", "template-b", key))
	require.Equal(t, createoperation.Mismatch, conflict.Ret.RetCode)
	crossVersion := keyedCreateRequest("retry", "template-a", key)
	crossVersion.Header.Set("X-Cube-Idempotency-Path", "/v2/sandboxes")
	require.Equal(t, createoperation.Mismatch, sendKeyedCreate(t, retry, crossVersion).Ret.RetCode)
	require.EqualValues(t, 1, creates.Load())
}

func TestKeyedCreateNetworkOverrideDiffersFromTemplateInheritance(t *testing.T) {
	openCreateOperationTestDB(t)
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		require.True(t, requiresPrivateRoute(req), "omitting the network setting inherits the private template")
		op := createoperation.FromContext(ctx)
		require.NoError(t, op.Dispatch(ctx, "node-a", "10.0.0.1"))
		response := createTestSuccess(req, op)
		response.TrafficAccessToken = "test-token"
		return response
	})
	private := false
	createSandboxDealCubeboxCreateReqWithTemplateFn = func(_ context.Context, req *types.CreateCubeSandboxReq) error {
		req.CubeNetworkConfig = mergeCubeNetworkConfigs(&types.CubeNetworkConfig{AllowPublicTraffic: &private}, req.CubeNetworkConfig)
		return nil
	}
	router := keyedCreateRouter()
	first := keyedCreateRequest("first", "base", "net-key")
	first.Header.Set("X-Cube-Idempotency-Scope", "caller")
	require.NotEmpty(t, sendKeyedCreate(t, router, first).SandboxID)
	retry := keyedCreateRequest("next", "base", "net-key")
	retry.Header.Set("X-Cube-Idempotency-Scope", "caller")
	retry.Body = io.NopCloser(strings.NewReader(`{"requestID":"next","annotations":{"cube.master.appsnapshot.template.id":"base"},"cube_network_config":{"allowPublicTraffic":true}}`))
	require.Equal(t, createoperation.Mismatch, sendKeyedCreate(t, router, retry).Ret.RetCode)
}

func TestKeyedCreateExplicitRestartPolicyAliases(t *testing.T) {
	openCreateOperationTestDB(t)
	var dispatched []string
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		op := createoperation.FromContext(ctx)
		require.NoError(t, op.Dispatch(ctx, "node-a", "10.0.0.1"))
		dispatched = append(dispatched, req.RestartPolicy)
		return createTestSuccess(req, op)
	})
	router := keyedCreateRouter()
	for _, tc := range []struct{ key, first, alias, different string }{
		{"never", "Never", "RESTART_POLICY_NEVER", "Always"},
		{"always", "RESTART_POLICY_ALWAYS", "Always", "OnFailure"},
		{"failure", "OnFailure", "RESTART_POLICY_ON_FAILURE", "Never"},
		{"inherit", "", "  ", "Never"},
	} {
		create := func(id, policy string) types.CreateCubeSandboxRes {
			req := keyedCreateRequest(id, "base", tc.key)
			if policy != "" {
				req.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(
					`{"requestID":%q,"annotations":{"cube.master.appsnapshot.template.id":"base"},"restart_policy":%q}`, id, policy)))
			}
			return sendKeyedCreate(t, router, req)
		}
		first := create("first", tc.first)
		require.NotEmpty(t, first.SandboxID)
		require.Equal(t, first.SandboxID, create("alias", tc.alias).SandboxID)
		if tc.first != "" {
			require.Equal(t, createoperation.Mismatch, create("inherit", "").Ret.RetCode)
		}
		require.Equal(t, createoperation.Mismatch, create("different", tc.different).Ret.RetCode)
		require.Equal(t, createoperation.Mismatch, create("invalid", "unknown").Ret.RetCode)
	}
	require.Equal(t, []string{"Never", "RESTART_POLICY_ALWAYS", "OnFailure", ""}, dispatched)
}

func TestKeyedCreateRootfsSizeReplay(t *testing.T) {
	openCreateOperationTestDB(t)
	var dispatched []string
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		op := createoperation.FromContext(ctx)
		require.NoError(t, op.Dispatch(ctx, "node-a", "10.0.0.1"))
		dispatched = append(dispatched, req.RootfsSize)
		return createTestSuccess(req, op)
	})
	router := keyedCreateRouter()
	create := func(key, id, size string) types.CreateCubeSandboxRes {
		t.Helper()
		body, err := json.Marshal(types.CreateCubeSandboxReq{
			Request: &types.Request{RequestID: id},
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "base",
				constants.CubeAnnotationAppSnapshotVersion:    templatecenter.DefaultTemplateVersion,
			},
			RootfsSize: size,
		})
		require.NoError(t, err)
		return sendKeyedCreate(t, router, keyedCreateRequestWithBody(key, bytes.NewReader(body)))
	}

	// The real v2 resolver rejects invalid sizes before looking up a template.
	resolve := createSandboxDealCubeboxCreateReqWithTemplateFn
	createSandboxDealCubeboxCreateReqWithTemplateFn = dealCubeboxCreateReqWithTemplate
	for _, invalid := range []string{"bad", "0", "2Pi", "4294967295.5"} {
		require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), create("resize", "invalid", invalid).Ret.RetCode)
	}
	createSandboxDealCubeboxCreateReqWithTemplateFn = resolve
	require.Empty(t, dispatched)

	first := create("resize", "first", "4Gi")
	require.NotEmpty(t, first.SandboxID)
	for _, alias := range []string{"4Gi", "4096Mi", "4294967296", "4.0Gi"} {
		require.Equal(t, first.SandboxID, create("resize", "retry", alias).SandboxID, alias)
	}
	for _, different := range []string{"3584Mi", "4294967295.5", "4294967295.9999", ""} {
		require.Equal(t, createoperation.Mismatch, create("resize", "different", different).Ret.RetCode, different)
	}
	require.Equal(t, []string{"4Gi"}, dispatched)

	omitted := create("inherit", "default", "")
	require.NotEmpty(t, omitted.SandboxID)
	require.Equal(t, omitted.SandboxID, create("inherit", "retry", "").SandboxID)
	require.Equal(t, createoperation.Mismatch, create("inherit", "invalid", "bad").Ret.RetCode)
	require.Equal(t, createoperation.Mismatch, create("inherit", "explicit", "1Gi").Ret.RetCode)

	// These targets share a backend allocation floor but request different byte counts.
	require.NotEmpty(t, create("small", "small", "512Mi").SandboxID)
	require.Equal(t, createoperation.Mismatch, create("small", "larger", "1Gi").Ret.RetCode)
	require.Equal(t, []string{"4Gi", "", "512Mi"}, dispatched)
}

func TestKeyedCreateChecksResolvedRuntimeBeforeDispatch(t *testing.T) {
	db := openCreateOperationTestDB(t)
	var dispatched []string
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		dispatched = append(dispatched, req.RuntimeHandler)
		op := createoperation.FromContext(ctx)
		if op == nil {
			return &types.CreateCubeSandboxRes{SandboxID: "unkeyed", Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
		}
		require.NoError(t, op.Dispatch(ctx, "node-a", "10.0.0.1"))
		return createTestSuccess(req, op)
	})
	resolve := createSandboxDealCubeboxCreateReqWithTemplateFn
	createSandboxDealCubeboxCreateReqWithTemplateFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) error {
		req.RuntimeHandler = req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
		return resolve(ctx, req)
	}
	router := keyedCreateRouter()
	for _, handler := range []string{constants.RuntimeHandlerRunc, "custom"} {
		rejected := sendKeyedCreate(t, router, keyedCreateRequest("unsupported", handler, "runtime-key"))
		require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), rejected.Ret.RetCode)
		require.Contains(t, rejected.Ret.RetMsg, "cube")
	}
	require.Empty(t, dispatched)
	requireNoCreateOperations(t, db)
	created := sendKeyedCreate(t, router, keyedCreateRequest("supported", constants.RuntimeHandlerCube, "runtime-key"))
	require.NotEmpty(t, created.SandboxID)
	unkeyed := unkeyedCreateRequest(constants.RuntimeHandlerRunc)
	require.Equal(t, "unkeyed", sendKeyedCreate(t, router, unkeyed).SandboxID)
	require.Equal(t, []string{constants.RuntimeHandlerCube, constants.RuntimeHandlerRunc}, dispatched)
}

func TestKeyedCreateMissingKeyEnvelope(t *testing.T) {
	req := keyedCreateRequest("missing", "template", "unused")
	req.Header.Del("Idempotency-Key")
	res := httptest.NewRecorder()
	keyedCreateRouter().ServeHTTP(res, req)
	require.Equal(t, http.StatusBadRequest, res.Code)
	var out types.Res
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &out))
	require.NotNil(t, out.Ret)
	require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), out.Ret.RetCode)
	require.Equal(t, "Idempotency-Key is required", out.Ret.RetMsg)
}

func TestKeyedCreateMockDirectUnsupported(t *testing.T) {
	db := openCreateOperationTestDB(t)
	installKeyedCreateRunner(t, sandbox.CreateSandbox)
	cfg := *config.GetConfig()
	common := *cfg.Common
	common.MockCreateDirect = true
	cfg.Common = &common
	patch := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config { return &cfg })
	t.Cleanup(patch.Reset)

	router := keyedCreateRouter()
	rejected := sendKeyedCreate(t, router, keyedCreateRequest("mock", "template", "mock-key"))
	require.Equal(t, 130655, rejected.Ret.RetCode)
	requireNoCreateOperations(t, db)

	unkeyed := unkeyedCreateRequest("template")
	require.Equal(t, int(errorcode.ErrorCode_Success), sendKeyedCreate(t, router, unkeyed).Ret.RetCode)
}

func TestKeyedCreateValidationFailureReleasesKey(t *testing.T) {
	openCreateOperationTestDB(t)
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		operation := createoperation.FromContext(ctx)
		require.NoError(t, operation.Dispatch(ctx, "node-a", "10.0.0.1"))
		return createTestSuccess(req, operation)
	})
	createSandboxDealCubeboxCreateReqWithTemplateFn = func(_ context.Context, req *types.CreateCubeSandboxReq) error {
		if req.RequestID == "invalid" {
			return templatecenter.ErrTemplateNotFound
		}
		return nil
	}
	router := keyedCreateRouter()
	failed := sendKeyedCreate(t, router, keyedCreateRequest("invalid", "missing", "same-key"))
	require.Equal(t, int(errorcode.ErrorCode_NotFound), failed.Ret.RetCode)
	created := sendKeyedCreate(t, router, keyedCreateRequest("valid", "present", "same-key"))
	require.NotEmpty(t, created.SandboxID)
}

func TestKeyedSnapshotCreateSharesReservedSandboxID(t *testing.T) {
	openCreateOperationTestDB(t)
	var reserved, promoted string
	oldReserve, oldPromote := reserveSnapshotCreateFn, createSandboxPromoteReservedSnapshotRefFn
	t.Cleanup(func() {
		reserveSnapshotCreateFn, createSandboxPromoteReservedSnapshotRefFn = oldReserve, oldPromote
	})
	reserveSnapshotCreateFn = func(_ context.Context, snapshot, sandboxID, nodeID, _ string) error {
		require.Equal(t, "snap-base", snapshot)
		require.Equal(t, "snapshot-node", nodeID)
		require.Empty(t, reserved)
		reserved = sandboxID
		return nil
	}
	createSandboxPromoteReservedSnapshotRefFn = func(_ context.Context, snapshot, sandboxID, nodeID, _ string) error {
		require.Equal(t, "snap-base", snapshot)
		require.Equal(t, "snapshot-node", nodeID)
		promoted = sandboxID
		return nil
	}
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		attempt := createoperation.FromContext(ctx)
		require.Equal(t, attempt.SandboxID(), req.Annotations[constants.CubeAnnotationDesiredSandboxID])
		require.Equal(t, reserved, attempt.SandboxID())
		require.NoError(t, attempt.Dispatch(ctx, "snapshot-node", "10.0.0.1"))
		result := createTestSuccess(req, attempt)
		result.HostID, result.HostIP = "snapshot-node", "10.0.0.1"
		return result
	})
	createSandboxDealCubeboxCreateReqWithTemplateFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) error {
		resolved := templateResolveResultFromContext(ctx)
		resolved.Kind, resolved.TemplateID = templatecenter.TemplateKindSnapshot, "snap-base"
		req.Annotations[constants.CubeAnnotationRuntimeSnapshotID] = "snap-base"
		req.DistributionScope = []string{"snapshot-node"}
		return nil
	}
	router := keyedCreateRouter()
	result := sendKeyedCreate(t, router, keyedCreateRequest("snapshot", "snap-base", "same-key"))
	require.NotEmpty(t, result.SandboxID)
	require.Equal(t, result.SandboxID, promoted)
	require.Equal(t, result.SandboxID,
		sendKeyedCreate(t, router, keyedCreateRequest("snapshot-retry", "snap-base", "same-key")).SandboxID)
}

func TestKeyedCreateCallerIsolationAndUnavailableStore(t *testing.T) {
	db := openCreateOperationTestDB(t)
	creates := 0
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		attempt := createoperation.FromContext(ctx)
		require.NoError(t, attempt.Dispatch(ctx, "node-a", "10.0.0.1"))
		creates++
		return createTestSuccess(req, attempt)
	})
	router := keyedCreateRouter()
	create := func(scope, template string) types.CreateCubeSandboxRes {
		req := keyedCreateRequest("caller", template, "shared-key")
		req.Header.Set("X-Cube-Idempotency-Scope", scope)
		return sendKeyedCreate(t, router, req)
	}
	createOperationDB = func() *gorm.DB { return nil }
	require.Equal(t, createoperation.Unavailable, create("first-caller", "template-a").Ret.RetCode)
	require.Zero(t, creates)
	createOperationDB = func() *gorm.DB { return db }
	first := create("first-caller", "template-a")
	second := create("second-caller", "template-b")
	require.NotEmpty(t, first.SandboxID)
	require.NotEmpty(t, second.SandboxID)
	require.NotEqual(t, first.SandboxID, second.SandboxID)
	require.Equal(t, first.SandboxID, create("first-caller", "template-a").SandboxID)
	require.Equal(t, second.SandboxID, create("second-caller", "template-b").SandboxID)
	require.Equal(t, 2, creates)

	private := keyedCreateRequest("private-anonymous", "template-b", "private-key")
	private.Body = io.NopCloser(strings.NewReader(`{
		"requestID":"private-anonymous",
		"cube_network_config":{"allowPublicTraffic":false}
	}`))
	require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), sendKeyedCreate(t, router, private).Ret.RetCode)
	require.Equal(t, 2, creates)
}

func TestKeyedCreateCanceledClientAndPrivateReplay(t *testing.T) {
	openCreateOperationTestDB(t)
	started, release := make(chan struct{}), make(chan struct{})
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		operation := createoperation.FromContext(ctx)
		if err := operation.Dispatch(ctx, "node-a", "10.0.0.1"); err != nil {
			t.Errorf("dispatch: %v", err)
			return &types.CreateCubeSandboxRes{}
		}
		close(started)
		<-release
		if ctx.Err() != nil {
			t.Errorf("client cancellation reached create: %v", ctx.Err())
		}
		result := createTestSuccess(req, operation)
		result.TrafficAccessToken = "original-token"
		return result
	})
	router := keyedCreateRouter()
	request := func() *http.Request {
		req := keyedCreateRequest("private", "template", "private-key")
		req.Header.Set("X-Cube-Idempotency-Scope", "shared")
		return req
	}
	ctx, cancel := context.WithCancel(request().Context())
	defer cancel()
	done := make(chan struct{})
	response := httptest.NewRecorder()
	go func() {
		defer close(done)
		router.ServeHTTP(response, request().WithContext(ctx))
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("original finished before dispatch: %s", response.Body.String())
	}
	cancel()
	close(release)
	<-done
	created := decodeKeyedCreate(t, response)
	require.Equal(t, "original-token", created.TrafficAccessToken)
	redis := miniredis.RunT(t)
	pool := wrapredis.GetRedisConnPoolWrap("keyed-create-test", &config.RedisConf{Nodes: redis.Addr(), MaxRetry: 1, MaxActive: 4})
	t.Cleanup(func() { pool.RedisConnPool.Close() })
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return pool })
	_, err := localcache.ClaimSandboxProxyMap(t.Context(), &proxytypes.SandboxProxyMap{
		SandboxID: created.SandboxID, HostID: "node-a", HostIP: "10.0.0.1",
		SandboxIP: "192.168.0.1", TrafficAccessToken: "current-token",
	})
	require.NoError(t, err)
	replayed := sendKeyedCreate(t, keyedCreateRouter(), request())
	require.Equal(t, created.SandboxID, replayed.SandboxID)
	require.Equal(t, "current-token", replayed.TrafficAccessToken)
	stripped, err := localcache.StripSandboxProxyDialFields(t.Context(), created.SandboxID, "node-a", "10.0.0.1")
	require.NoError(t, err)
	require.True(t, stripped)
	paused := sendKeyedCreate(t, router, request())
	require.Equal(t, created.SandboxID, paused.SandboxID)
	require.Equal(t, "current-token", paused.TrafficAccessToken)
	require.NoError(t, localcache.DeleteSandboxProxyMap(t.Context(), created.SandboxID))
	missing := sendKeyedCreate(t, router, request())
	require.Equal(t, createoperation.RouteMissing, missing.Ret.RetCode)
	require.Empty(t, missing.TrafficAccessToken)
	redis.SetError("ERR route read failed")
	require.Equal(t, createoperation.Unavailable, sendKeyedCreate(t, router, request()).Ret.RetCode)
}

func TestKeyedCreateKeepsUnconfirmedDispatchAfterTimeout(t *testing.T) {
	db := openCreateOperationTestDB(t)
	creates := 0
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		operation := createoperation.FromContext(ctx)
		require.NoError(t, operation.Dispatch(ctx, "node-a", "10.0.0.1"))
		creates++
		return &types.CreateCubeSandboxRes{
			Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: "node A RPC timeout"},
		}
	})
	first := sendKeyedCreate(t, keyedCreateRouter(), keyedCreateRequest("first", "template", "timeout-key"))
	require.Equal(t, createoperation.Unknown, first.Ret.RetCode)
	require.Equal(t, "create_ret_code=130595", first.Ret.RetMsg)
	// Move beyond every finite replay or response window without sleeping.
	require.NoError(t, db.Model(&createoperation.Record{}).Where("request_id = ?", "first").Update("expires_at", 1).Error)
	require.NoError(t, createoperation.Prune(t.Context(), db))
	retry := sendKeyedCreate(t, keyedCreateRouter(), keyedCreateRequest("retry", "template", "timeout-key"))
	require.Equal(t, createoperation.Unknown, retry.Ret.RetCode)
	require.Equal(t, "sandbox create idempotency result", retry.Ret.RetMsg)
	require.Equal(t, 1, creates)
}

func TestKeyedCreateLostResultWrite(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			db := openCreateOperationTestDB(t)
			creates := 0
			installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
				attempt := createoperation.FromContext(ctx)
				require.NoError(t, attempt.Dispatch(ctx, "node-a", "10.0.0.1"))
				creates++
				return createTestSuccess(req, attempt)
			})
			updates := db.Callback().Update()
			var putFault func(string, func(*gorm.DB)) error
			if committed {
				putFault = updates.After("gorm:commit_or_rollback_transaction").Register
			} else {
				putFault = updates.Before("gorm:update").Register
			}
			const fault = "test_drop_create_result"
			require.NoError(t, putFault(fault, func(tx *gorm.DB) {
				if fields, ok := tx.Statement.Dest.(map[string]any); ok && fields["result"] != nil {
					_ = tx.AddError(errors.New("create result write interrupted"))
				}
			}))
			first := sendKeyedCreate(t, keyedCreateRouter(), keyedCreateRequest("original", "base", "result-key"))
			require.Equal(t, createoperation.Unknown, first.Ret.RetCode)
			require.Equal(t, "sandbox create idempotency result", first.Ret.RetMsg)
			require.NoError(t, updates.Remove(fault))
			retry := sendKeyedCreate(t, keyedCreateRouter(), keyedCreateRequest("retry", "base", "result-key"))
			if committed {
				require.NotEmpty(t, retry.SandboxID)
				require.Equal(t, "original", retry.RequestID)
			} else {
				require.Equal(t, createoperation.Unknown, retry.Ret.RetCode)
			}
			require.Equal(t, 1, creates)
		})
	}
}

func TestKeyedCreateFencesOldOwnerAndExpiresSuccess(t *testing.T) {
	db := openCreateOperationTestDB(t)
	oldReady, resumeOld := make(chan struct{}), make(chan struct{})
	var creates atomic.Int32
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		attempt := createoperation.FromContext(ctx)
		if req.RequestID == "old" {
			close(oldReady)
			<-resumeOld
		}
		if err := attempt.Dispatch(ctx, "node-a", "10.0.0.1"); err != nil {
			return &types.CreateCubeSandboxRes{Ret: &types.Ret{RetCode: createoperation.Unavailable}}
		}
		creates.Add(1)
		return createTestSuccess(req, attempt)
	})
	router, second := keyedCreateRouter(), keyedCreateRouter()
	old := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(old, keyedCreateRequest("old", "base", "expired-lease"))
	}()
	select {
	case <-oldReady:
	case <-done:
		t.Fatalf("original finished before dispatch: %s", old.Body.String())
	}
	defer func() {
		select {
		case <-done:
		default:
			close(resumeOld)
			<-done
		}
	}()
	require.NoError(t, db.Model(&createoperation.Record{}).Where("request_id = ?", "old").Update("expires_at", 1).Error)
	created := sendKeyedCreate(t, second, keyedCreateRequest("new", "base", "expired-lease"))
	require.NotEmpty(t, created.SandboxID)
	close(resumeOld)
	<-done
	require.Equal(t, createoperation.Unavailable, decodeKeyedCreate(t, old).Ret.RetCode)
	require.Equal(t, created.SandboxID,
		sendKeyedCreate(t, router, keyedCreateRequest("retry", "base", "expired-lease")).SandboxID)
	require.EqualValues(t, 1, creates.Load())
	require.NoError(t, db.Model(&createoperation.Record{}).Where("request_id = ?", "new").Update("expires_at", 1).Error)
	require.NoError(t, createoperation.Prune(t.Context(), db))
	fresh := sendKeyedCreate(t, second, keyedCreateRequest("after-window", "updated", "expired-lease"))
	require.NotEmpty(t, fresh.SandboxID)
	require.NotEqual(t, created.SandboxID, fresh.SandboxID)
	require.EqualValues(t, 2, creates.Load())
}

type createTimeoutNode struct {
	cubebox.UnimplementedCubeboxMgrServer
	called chan *cubebox.RunCubeSandboxRequest
	reply  chan struct{}
}

func (n *createTimeoutNode) Create(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	select {
	case n.called <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-n.reply:
		return nil, status.Error(codes.DeadlineExceeded, "response lost after starting VM")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestKeyedCreateCubeletRPCTimeoutDoesNotReschedule(t *testing.T) {
	db := openCreateOperationTestDB(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	service := &createTimeoutNode{called: make(chan *cubebox.RunCubeSandboxRequest, 2), reply: make(chan struct{})}
	server := grpc.NewServer()
	cubebox.RegisterCubeboxMgrServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	pool, err := grpcpool.New("keyed-create-test", listener.Addr().String(), grpcpool.SingleConnDefaultOptions)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	installKeyedCreateRunner(t, func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return sandbox.CreateSandbox(ctx, req)
	})
	createSandboxDealCubeboxCreateReqWithTemplateFn = func(_ context.Context, req *types.CreateCubeSandboxReq) error {
		req.Containers = []*types.Container{{
			Name: "base", Image: &types.ImageSpec{Image: "base"}, Resources: &types.Resource{Cpu: "1", Mem: "512Mi"},
		}}
		return nil
	}
	nodeA := &node.Node{InsID: "node-a", IP: "127.0.0.1"}
	nodeB := &node.Node{InsID: "node-b", IP: "127.0.0.2"}
	var submissions, selections atomic.Int32
	var workers sync.WaitGroup
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	// Map node A's configured endpoint to the test's ephemeral listener.
	nodeAAddr := cubelet.GetCubeletAddr(nodeA.HostIP())
	patches.ApplyFunc(grpcconn.GetWorkerConn, func(_ context.Context, addr string) (grpcpool.Conn, error) {
		if addr != nodeAAddr {
			return nil, fmt.Errorf("unexpected Cubelet endpoint %s", addr)
		}
		return pool.Get()
	})
	patches.ApplyFunc(scheduler.AddBufferTask, func(task interface{}, _ string) {
		submissions.Add(1)
		workers.Go(task.(bufferqueue.WorkHandler).Handle)
	})
	patches.ApplyFunc(scheduler.Select, func(*selctx.SelectorCtx) (*node.Node, error) {
		if selections.Add(1) == 1 {
			return nodeA, nil
		}
		return nodeB, nil
	})
	patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
		if id == nodeA.ID() {
			return nodeA, true
		}
		return nodeB, true
	})
	patches.ApplyFunc(localcache.IncrNodeConcurrent, func(*node.Node) error { return nil })
	patches.ApplyFunc(localcache.DecrNodeConcurrent, func(*node.Node) error { return nil })

	router := keyedCreateRouter()
	first, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(first, keyedCreateRequest("original-rpc", "base", "rpc-timeout"))
	}()
	releaseRPC := sync.OnceFunc(func() { close(service.reply) })
	t.Cleanup(func() {
		releaseRPC()
		server.Stop()
		<-done
		workers.Wait()
	})
	select {
	case req := <-service.called:
		var row createoperation.Record
		require.NoError(t, db.Take(&row, "request_id = ?", "original-rpc").Error)
		require.Equal(t, nodeA.ID(), row.NodeID)
		require.Equal(t, constants.RuntimeHandlerCube, req.GetRuntimeHandler(), "do not fall back to an OCI node default")
		require.Equal(t, row.SandboxID, req.Annotations[constants.CubeAnnotationDesiredSandboxID])
	case <-done:
		t.Fatalf("original finished before reaching gRPC: %s", first.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("Cubelet did not receive Create")
	}
	releaseRPC()
	<-done
	require.Equal(t, createoperation.Unknown, decodeKeyedCreate(t, first).Ret.RetCode)
	server.Stop()
	retry := sendKeyedCreate(t, keyedCreateRouter(), keyedCreateRequest("retry", "base", "rpc-timeout"))
	require.Equal(t, createoperation.Unknown, retry.Ret.RetCode)
	require.EqualValues(t, 1, submissions.Load())
	require.EqualValues(t, 1, selections.Load())
	require.Empty(t, service.called)
}

func installKeyedCreateRunner(t *testing.T, run func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes) {
	t.Helper()
	oldResolve, oldRun := createSandboxDealCubeboxCreateReqWithTemplateFn, createSandboxRunFn
	t.Cleanup(func() {
		createSandboxDealCubeboxCreateReqWithTemplateFn, createSandboxRunFn = oldResolve, oldRun
	})
	createSandboxDealCubeboxCreateReqWithTemplateFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) error {
		resolved := templateResolveResultFromContext(ctx)
		resolved.TemplateID = req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
		resolved.Kind = templatecenter.TemplateKindTemplate
		return nil
	}
	createSandboxRunFn = run
}

func createTestSuccess(req *types.CreateCubeSandboxReq, op *createoperation.Attempt) *types.CreateCubeSandboxRes {
	return &types.CreateCubeSandboxRes{
		RequestID: req.RequestID, SandboxID: op.SandboxID(),
		Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
	}
}

func openCreateOperationTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/create.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&createoperation.Record{}))
	oldDB := createOperationDB
	t.Cleanup(func() { createOperationDB = oldDB })
	createOperationDB = func() *gorm.DB { return db }
	return db
}

func requireNoCreateOperations(t *testing.T, db *gorm.DB) {
	t.Helper()
	var records int64
	require.NoError(t, db.Model(&createoperation.Record{}).Count(&records).Error)
	require.Zero(t, records)
}

func keyedCreateRouter() *gin.Engine {
	router := gin.New()
	RegisterCubeRoutes(router.Group("/cube"))
	return router
}

func unkeyedCreateRequest(template string) *http.Request {
	req := keyedCreateRequest("unkeyed", template, "unused")
	req.URL.Path = "/cube/sandbox"
	req.Header = make(http.Header)
	return req
}

func keyedCreateRequest(requestID, template, key string) *http.Request {
	return keyedCreateRequestWithBody(key, strings.NewReader(fmt.Sprintf(
		`{"requestID":%q,"annotations":{"cube.master.appsnapshot.template.id":%q}}`, requestID, template,
	)))
}

func keyedCreateRequestWithBody(key string, body io.Reader) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/cube/sandbox/idempotent", body)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("X-Cube-Idempotency-Scope", "anonymous")
	req.Header.Set("X-Cube-Idempotency-Path", "/sandboxes")
	return req.WithContext(CubeLog.WithRequestTrace(req.Context(), &CubeLog.RequestTrace{}))
}

func sendKeyedCreate(t *testing.T, router http.Handler, req *http.Request) types.CreateCubeSandboxRes {
	t.Helper()
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	return decodeKeyedCreate(t, res)
}

func decodeKeyedCreate(t *testing.T, res *httptest.ResponseRecorder) types.CreateCubeSandboxRes {
	t.Helper()
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var out types.CreateCubeSandboxRes
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &out))
	return out
}
