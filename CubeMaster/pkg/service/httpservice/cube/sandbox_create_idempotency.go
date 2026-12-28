// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/createoperation"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

var (
	createOperationDB     = templatecenter.GetDB
	readCreateReplayRoute = localcache.ReadProxyRoute
	createKeyPattern      = regexp.MustCompile(`^[a-z0-9-]{1,255}$`)
)

func keyedSandboxCreate(r *http.Request, rt *CubeLog.RequestTrace, req *types.CreateCubeSandboxReq, rsp *types.Res) interface{} {
	reply := func(code int, message string) *types.Res {
		rt.RetCode = int64(code)
		rsp.Ret = &types.Ret{RetCode: code, RetMsg: message}
		return rsp
	}
	key, scope, path := r.Header.Get("Idempotency-Key"), r.Header.Get("X-Cube-Idempotency-Scope"), r.Header.Get("X-Cube-Idempotency-Path")
	if len(r.Header.Values("Idempotency-Key")) != 1 || !createKeyPattern.MatchString(key) ||
		scope == "" || len(scope) > 128 || (path != "/sandboxes" && path != "/v2/sandboxes") {
		return reply(int(errorcode.ErrorCode_MasterParamsError), "invalid create idempotency context")
	}
	if utf8.RuneCountInString(req.RequestID) > 128 {
		return reply(int(errorcode.ErrorCode_MasterParamsError), "requestID exceeds 128 characters")
	}
	if requiresPrivateRoute(req) && scope == "anonymous" {
		return reply(int(errorcode.ErrorCode_MasterParamsError), "idempotent private create requires authenticated CubeAPI")
	}
	// Template resolution and validation must still see the original request.
	fingerprintReq := *req
	if req.RootfsSize != "" {
		size, err := sandbox.ParseRootfsSize(req.RootfsSize)
		// Quantity.Value rounds up fractional bytes. Only use an exact conversion.
		if err == nil && size.CmpInt64(size.Value()) == 0 {
			fingerprintReq.RootfsSize = strconv.FormatInt(size.Value(), 10)
		}
	}
	budget := time.Duration(config.GetConfig().CubeletConf.CreateTimeoutInsec)*time.Second + time.Minute
	attempt, replay, code, err := createoperation.Claim(r.Context(), createOperationDB(), scope, key, path, &fingerprintReq, budget)
	if err != nil {
		log.G(r.Context()).Warnf("claim sandbox create operation: %v", err)
	}
	if code != 0 {
		return reply(code, "sandbox create idempotency result")
	}
	if replay != nil {
		if replay.PrivateRoute {
			route, state := readCreateReplayRoute(r.Context(), replay.SandboxID)
			if state == localcache.RouteReadGone {
				return reply(createoperation.RouteMissing, "sandbox access route is missing")
			}
			if state != localcache.RouteReadFound || route == nil || route.SandboxID != replay.SandboxID ||
				(!route.AllowPublicTraffic && route.TrafficAccessToken == "") {
				return reply(createoperation.Unavailable, "sandbox access metadata is unavailable")
			}
			if !route.AllowPublicTraffic {
				replay.TrafficAccessToken = route.TrafficAccessToken
			}
		}
		rt.RetCode = int64(replay.Ret.RetCode)
		return replay.CreateCubeSandboxRes
	}

	// The client may disconnect while the Master is still finalizing the
	// original sandbox. The Master retains a bounded execution deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), budget)
	defer cancel()
	// Background scheduling and metrics can outlive the response, which
	// updates the HTTP trace in place.
	ctx = CubeLog.WithRequestTrace(ctx, rt.DeepCopy())
	go attempt.KeepPending(ctx)
	result := executeSandboxCreate(attempt.Context(ctx), rt, req, rsp)
	created, _ := result.(*types.CreateCubeSandboxRes)
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelWrite()
	code, err = attempt.Finish(writeCtx, created)
	if err != nil {
		log.G(ctx).Warnf("finish sandbox create operation: %v", err)
	}
	// Preserve only the numeric cause on the first response. Node messages
	// can contain internal details, and a failed RPC does not rule out a VM.
	if code == createoperation.Unknown && created != nil && created.Ret != nil {
		cause := created.Ret.RetCode
		if cause > 0 && cause != int(errorcode.ErrorCode_Success) && cause != createoperation.Unknown {
			return reply(code, "create_ret_code="+strconv.Itoa(cause))
		}
	}
	if code != 0 {
		return reply(code, "sandbox create idempotency result")
	}
	return result
}

func requiresPrivateRoute(req *types.CreateCubeSandboxReq) bool {
	return req.CubeNetworkConfig != nil && req.CubeNetworkConfig.AllowPublicTraffic != nil &&
		!*req.CubeNetworkConfig.AllowPublicTraffic
}
