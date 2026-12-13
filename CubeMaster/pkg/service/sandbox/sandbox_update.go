// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"reflect"
	"slices"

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
}

type updateStagesKey struct{}

func startUpdateStages(ctx context.Context, action string, attrs ...attribute.KeyValue) (*updateStages, context.Context) {
	s := &updateStages{root: ctx}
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
	if err := validateDistributionScope(req.DistributionScope); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		return
	}
	if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
		rsp.Ret = ret
		return
	}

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
		}
		return nil
	})
	if err != nil {
		applyLifecycleLockError(rsp, err)
	}
	return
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
// Persist only removals before contacting the node. Recording the full policy
// first could grant access on resume that the node never accepted.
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

// The caller holds the sandbox lifecycle lock through both writes and the RPC.
func updateSandboxNetworkOnNode(ctx context.Context, req *types.UpdateNetworkRequest, hostIP string) *types.Ret {
	// An empty request can revoke the last credential. Reading only for
	// nonempty lists would miss that case. Get returns a detached copy.
	spec, err := sandboxspec.Get(ctx, req.SandboxID)
	// A legacy sandbox may have no stored spec. Permit only a policy
	// without credentials in that case. Never synthesize a partial spec
	// or treat a storage failure as evidence that bindings are absent.
	legacy := errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) && len(req.CubeNetworkConfig.Credentials) == 0
	if legacy {
		spec = &types.CreateCubeSandboxReq{}
	} else if err != nil || spec == nil {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterUnavailable), RetMsg: "network binding state unavailable; retry the request"}
	}
	current, next := spec.CubeNetworkConfig, req.CubeNetworkConfig.DeepCopy()
	if len(next.Credentials) > 0 && !restoreCredentialBindings(current, next) {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterParamsError), RetMsg: "unknown credential environment variable"}
	}
	if current != nil && len(next.Credentials) < len(current.Credentials) {
		// Persist the intersection using OLD values, hosts and rules. Never
		// roll this back: an RPC error may mean the acknowledgement was lost.
		keep := make(map[string]bool, len(next.Credentials))
		for _, c := range next.Credentials {
			keep[c.Name] = true
		}
		current.Credentials = slices.DeleteFunc(current.Credentials, func(c *cubebox.AgentCredential) bool {
			return c == nil || !keep[c.Name]
		})
		spec.CredentialRevocationPending = true
		if err := persistSandboxNetworkSpec(ctx, req.SandboxID, hostIP, spec); err != nil {
			return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterUnavailable), RetMsg: "could not record credential removal; retry the request"}
		}
	}
	cubeletReq := &cubebox.UpdateCubeSandboxRequest{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction: "network",
			constants.CubeAnnotationsInsType:      req.InstanceType,
		},
		CubeNetworkConfig: mapCubeNetworkConfig(next),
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
	// If the last acknowledgement was lost, replay the RPC but don't rewrite
	// an already committed empty binding set. Pending removals always need a save.
	requirePersistence := spec.CredentialRevocationPending || len(next.Credentials) > 0
	if !legacy && (requirePersistence || !reflect.DeepEqual(current, next)) {
		spec.CubeNetworkConfig = next
		spec.CredentialRevocationPending = false
		if err := persistSandboxNetworkSpec(ctx, req.SandboxID, hostIP, spec); err != nil && requirePersistence {
			return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterUnavailable), RetMsg: "node applied policy but saving it failed; retry the full network request"}
		}
	}
	if lifecyclePublisher.Enabled() {
		fields := webhook.LifecycleFields{Network: &webhook.NetworkFields{AllowOut: req.CubeNetworkConfig.AllowOut, DenyOut: req.CubeNetworkConfig.DenyOut, DenyInternet: req.CubeNetworkConfig.AllowInternetAccess != nil && !*req.CubeNetworkConfig.AllowInternetAccess}}
		lifecyclePublisher.PublishContext(ctx, webhook.TypeUpdated, req.SandboxID, "", fields)
	}
	return result
}

// The running guest cannot receive new environment variables on a policy PUT.
// Resolve names from this sandbox under its lifecycle lock, never from the caller.
func restoreCredentialBindings(current, next *types.CubeNetworkConfig) bool {
	if current == nil {
		return false
	}
	byName := make(map[string]string, len(current.Credentials))
	for _, c := range current.Credentials {
		if c != nil {
			byName[c.Name] = c.Placeholder
		}
	}
	for _, c := range next.Credentials {
		if c == nil || byName[c.Name] == "" {
			return false
		}
		c.Placeholder = byName[c.Name]
		delete(byName, c.Name)
	}
	return true
}

func persistSandboxNetworkSpec(ctx context.Context, sandboxID, hostIP string, spec *types.CreateCubeSandboxReq) error {
	opts := sandboxspec.PutOptions{HostIP: hostIP}
	if n, ok := localcache.GetNodesByIp(hostIP); ok {
		opts.HostID = n.ID()
	}
	if err := sandboxspec.Put(ctx, sandboxID, spec, opts); err != nil {
		log.G(ctx).Errorf("update network: cannot persist policy: sandbox=%s", sandboxID)
		return err
	}
	return nil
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
