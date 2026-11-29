// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type updateStages struct {
	root     context.Context
	prepare  string
	runtime  string
	finalize string
	active   trace.Span
	cur      context.Context
}

type updateStagesKey struct{}

func startUpdateStages(ctx context.Context, action string, attrs ...attribute.KeyValue) (*updateStages, context.Context) {
	s := &updateStages{root: ctx, cur: ctx}
	switch action {
	case "pause":
		s.prepare, s.runtime, s.finalize = telemetry.SpanSandboxPausePrepare,
			telemetry.SpanSandboxPauseRuntime, telemetry.SpanSandboxPauseFinalize
	case "resume":
		s.prepare, s.runtime, s.finalize = telemetry.SpanSandboxResumePrepare,
			telemetry.SpanSandboxResumeRuntime, telemetry.SpanSandboxResumeFinalize
	}
	return s, s.enter(ctx, s.prepare, attrs...)
}

func (s *updateStages) enter(base context.Context, name string, attrs ...attribute.KeyValue) context.Context {
	if s.active != nil {
		telemetry.EndWithCode(s.active, telemetry.SuccessCode)
	}
	stageCtx, span := telemetry.StartIfTraced(telemetry.DetachTrace(base, s.root), name,
		trace.WithAttributes(attrs...))
	s.active = span
	s.cur = stageCtx
	return context.WithValue(stageCtx, updateStagesKey{}, s)
}

func (s *updateStages) end(code int) {
	if s == nil || s.active == nil {
		return
	}
	telemetry.EndWithCode(s.active, code)
	s.active = nil
}

func (s *updateStages) annotate(attrs ...attribute.KeyValue) {
	if s == nil {
		return
	}
	trace.SpanFromContext(s.root).SetAttributes(attrs...)
}

func updateStagesFrom(ctx context.Context) *updateStages {
	s, _ := ctx.Value(updateStagesKey{}).(*updateStages)
	return s
}

func currentStageCtx(ctx context.Context) context.Context {
	if s := updateStagesFrom(ctx); s != nil && s.cur != nil {
		return s.cur
	}
	return ctx
}

func Update(ctx context.Context, req *types.UpdateRequest) (rsp *types.Res) {
	rsp = &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	if req.Action == "pause" || req.Action == "resume" {
		stages, sctx := startUpdateStages(ctx, req.Action,
			attribute.String(telemetry.AttrSandboxID, req.SandboxID),
			attribute.String(telemetry.AttrRequestID, req.RequestID))
		ctx = sctx
		trace.SpanFromContext(stages.root).SetAttributes(attribute.String(telemetry.AttrAction, req.Action))
		defer func() {
			if r := recover(); r != nil {
				stages.end(int(errorcode.ErrorCode_MasterInternalError))
				panic(r)
			}
			stages.end(int(rsp.Ret.RetCode))
		}()
	}
	defer func() {
		logger := log.G(ctx).WithFields(map[string]interface{}{
			"RequestId": req.RequestID,
			"RetCode":   int64(rsp.Ret.RetCode),
		})
		logger.Infof("Update:%+v", utils.InterfaceToString(req))
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			logger.Errorf("Update fail:%+v", utils.InterfaceToString(rsp))
		}
	}()

	if req.SandboxID == "" || req.InstanceType == "" || req.Action == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide InstanceType,SandboxID,Action"
		return
	}
	if req.Action != "pause" && req.Action != "resume" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "action should be pause or resume"
		return
	}
	if req.Action == "resume" && req.Timeout != nil && *req.Timeout < types.NeverTimeout {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "timeout must be >= -1 (use -1 for never timeout)"
		return
	}
	if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
		rsp.Ret = ret
		return
	}
	// Pause snapshots guest memory; a tinyvm sandbox has none. Refuse before
	// taking the sandbox lock so the sandbox stays usable.
	if IsTinyVMSandbox(ctx, req.SandboxID) {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "tinyvm sandboxes do not support pause or resume"
		return
	}

	// Covers API pause/resume and CLM auto-pause/auto-resume (both hit Update).
	// Hold until pause/resume reaches a terminal Master outcome; concurrent
	// delete/resume/pause on the same sandboxID must wait or Conflict.
	lockOpts := sandboxlock.Options{Value: req.Action}
	switch req.Action {
	case "pause":
		lockOpts.TTL = sandboxlock.PauseTTL
	case "resume":
		lockOpts.TTL = sandboxlock.ResumeTTL
	}
	err := sandboxlock.WithLock(ctx, req.SandboxID, lockOpts, func(ctx context.Context) error {
		// Client/HTTP cancel must not abort bookkeeping or release the lock
		// while SAVE/Create/Destroy is still in flight on Cubelet.
		ctx = context.WithoutCancel(ctx)
		hostID, hostIP, source := resolveSandboxHostAuthoritative(ctx, req.SandboxID)
		if source == hostSourceNone {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			rsp.Ret.RetMsg = "sandbox not found"
			return nil
		}
		if config.GetConfig().Common.MockUpdateAction {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_Success)
			rsp.Ret.RetMsg = "mock update action success"
			return nil
		}

		switch req.Action {
		case "pause":
			*rsp = *pauseSandbox(ctx, req, hostID, hostIP)
		case "resume":
			*rsp = *resumeFromPauseSnapshot(ctx, req, hostIP)
			if rsp.Ret.RetCode == int(errorcode.ErrorCode_Success) {
				publishUpdateTimeout(currentStageCtx(ctx), req)
			}
		}
		return nil
	})
	if err != nil {
		applyLifecycleLockError(rsp, err)
	}
	return
}

// publishUpdateTimeout persists a resume-supplied timeout into lifecycle
// metadata once the sandbox is running again. A positive Timeout replaces the
// stored timeout and opens a new window from now; -1 (NeverTimeout) marks the
// sandbox as never expiring. Nil or 0 keeps the stored timeout unchanged.
// Best effort by design: metadata failures are logged and never alter the
// already-successful resume response.
func publishUpdateTimeout(ctx context.Context, req *types.UpdateRequest) {
	if req == nil || req.Action != "resume" || req.Timeout == nil || *req.Timeout == 0 {
		return
	}
	// refreshTimeoutMeta updates lifecycle metadata through the timeout
	// provider. Resume does not return endAt, so the computed value is
	// intentionally ignored.
	refreshTimeoutMeta(ctx, req.SandboxID, *req.Timeout)
}

func applyLifecycleLockError(rsp *types.Res, err error) {
	if rsp == nil || err == nil {
		return
	}
	switch {
	case errors.Is(err, sandboxlock.ErrLockNotAcquired):
		rsp.Ret.RetCode = int(errorcode.ErrorCode_Conflict)
		rsp.Ret.RetMsg = "sandbox lifecycle operation in progress; retry later"
	case errors.Is(err, sandboxlock.ErrRedisUnavailable):
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterInternalError)
		rsp.Ret.RetMsg = err.Error()
	default:
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterInternalError)
		rsp.Ret.RetMsg = err.Error()
	}
}

// UpdateNetwork implements POST /cube/sandbox/network: it replaces a running
// sandbox's egress policy in place.
//
// Held under the same per-sandbox lifecycle lock as pause/resume/delete, so a
// policy update can neither interleave with a pause that is packaging the
// sandbox nor with a delete that is tearing it down.
//
// The node is updated before sandboxspec because sandboxspec is what a later
// clone or resume replays: recording a policy the node rejected would hand that
// policy to every descendant of this sandbox. A failed spec write is logged and
// not surfaced — the update itself did take effect — but it does mean a clone
// taken before the next successful write inherits the older policy.
func UpdateNetwork(ctx context.Context, req *types.UpdateNetworkRequest) (rsp *types.UpdateNetworkRes) {
	rsp = &types.UpdateNetworkRes{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	if req.SandboxID == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide SandboxID"
		return
	}
	if req.CubeNetworkConfig == nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide cube_network_config"
		return
	}
	if err := validateCubeNetworkConfig(req.CubeNetworkConfig); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		return
	}
	if r := normalizeSandboxIDInReq(ctx, &req.SandboxID); r != nil {
		rsp.Ret = r
		rsp.SandboxID = req.SandboxID
		return
	}
	rsp.SandboxID = req.SandboxID

	lockErr := sandboxlock.WithLock(ctx, req.SandboxID, sandboxlock.Options{
		Value: "network",
		TTL:   sandboxlock.LifecycleTTL,
	}, func(ctx context.Context) error {
		// A client disconnect must not abandon the update between the node and
		// sandboxspec, which would leave the two disagreeing until the next write.
		ctx = context.WithoutCancel(ctx)
		_, hostIP, source := resolveSandboxHostAuthoritative(ctx, req.SandboxID)
		if source == hostSourceNone {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_NotFound)
			rsp.Ret.RetMsg = "sandbox not found"
			return nil
		}
		*rsp.Ret = *updateSandboxNetworkOnNode(ctx, req, hostIP)
		return nil
	})
	if lockErr != nil {
		applyLifecycleLockError(&types.Res{Ret: rsp.Ret}, lockErr)
	}
	return
}

// updateSandboxNetworkOnNode pushes the policy to Cubelet and, once the node has
// accepted it, records it as the sandbox's canonical spec.
func updateSandboxNetworkOnNode(ctx context.Context, req *types.UpdateNetworkRequest, hostIP string) *types.Ret {
	cubeletReq := &cubebox.UpdateCubeSandboxRequest{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction: "network",
			constants.CubeAnnotationsInsType:      req.InstanceType,
		},
		CubeNetworkConfig: mapCubeNetworkConfig(req.CubeNetworkConfig),
	}
	cubeRsp, err := cubelet.Update(ctx, cubelet.GetCubeletAddr(hostIP), cubeletReq)
	if err != nil || cubeRsp.GetRet() == nil {
		msg := "cubelet update network response is nil"
		if err != nil {
			msg = err.Error()
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: msg}
	}
	result := &types.Ret{
		RetCode: int(cubeRsp.GetRet().GetRetCode()),
		RetMsg:  cubeRsp.GetRet().GetRetMsg(),
	}
	if result.RetCode != int(errorcode.ErrorCode_Success) {
		return result
	}
	persistSandboxNetworkSpec(ctx, req, hostIP)
	if lifecyclePublisher.Enabled() {
		fields := webhook.LifecycleFields{Network: &webhook.NetworkFields{AllowOut: req.CubeNetworkConfig.AllowOut, DenyOut: req.CubeNetworkConfig.DenyOut, DenyInternet: req.CubeNetworkConfig.AllowInternetAccess != nil && !*req.CubeNetworkConfig.AllowInternetAccess}}
		lifecyclePublisher.PublishContext(ctx, webhook.TypeUpdated, req.SandboxID, "", fields)
	}
	return result
}

// persistSandboxNetworkSpec rewrites the stored create spec so clone, snapshot
// and resume replay the new policy instead of the one the sandbox was born
// with. Best-effort by design: the node already enforces the new policy, and
// sandboxspec is recovery-friendly.
func persistSandboxNetworkSpec(ctx context.Context, req *types.UpdateNetworkRequest, hostIP string) {
	spec, err := sandboxspec.Get(ctx, req.SandboxID)
	if err != nil || spec == nil {
		log.G(ctx).Warnf("update network: load sandbox spec failed, clone will replay the old policy: sandbox=%s err=%v",
			req.SandboxID, err)
		return
	}
	spec.CubeNetworkConfig = req.CubeNetworkConfig.DeepCopy()
	opts := sandboxspec.PutOptions{HostIP: hostIP}
	if n, ok := localcache.GetNodesByIp(hostIP); ok {
		opts.HostID = n.ID()
	}
	if err := sandboxspec.Put(ctx, req.SandboxID, spec, opts); err != nil {
		log.G(ctx).Errorf("update network: persist sandbox spec failed, clone will replay the old policy: sandbox=%s err=%v",
			req.SandboxID, err)
	}
}

// hostSource reports which backing store answered a host resolution.
type hostSource int

const (
	hostSourceNone hostSource = iota
	hostSourceRoute
	hostSourcePause
)

// resolveSandboxHost tries the route, then the pause binding.
func resolveSandboxHost(ctx context.Context, sandboxID string) (hostID, hostIP string, source hostSource) {
	if hostID, hostIP, ok := SandboxHost(ctx, sandboxID); ok {
		return hostID, hostIP, hostSourceRoute
	}
	if hostID, hostIP, ok := pauseBindingHost(ctx, sandboxID); ok {
		return hostID, hostIP, hostSourcePause
	}
	return "", "", hostSourceNone
}

// resolveSandboxHostAuthoritative reads the shared route, with the pause-binding
// fallback.
func resolveSandboxHostAuthoritative(ctx context.Context, sandboxID string) (hostID, hostIP string, source hostSource) {
	if res := sandboxRouteAuthoritative(ctx, sandboxID); res.Host.IP != "" {
		return res.Host.ID, res.Host.IP, hostSourceRoute
	}
	if hostID, hostIP, ok := pauseBindingHost(ctx, sandboxID); ok {
		return hostID, hostIP, hostSourcePause
	}
	return "", "", hostSourceNone
}

// ResolveEventHostIP returns the sandbox's node. Not inlined for gomonkey tests.
//
//go:noinline
func ResolveEventHostIP(ctx context.Context, sandboxID string) (hostIP string, fromPause bool) {
	_, hostIP, source := resolveSandboxHost(ctx, sandboxID)
	return hostIP, source == hostSourcePause
}
