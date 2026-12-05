// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func DestroySandbox(ctx context.Context, req *types.DeleteCubeSandboxReq) (rsp *types.DeleteCubeSandboxRes) {
	rsp = &types.DeleteCubeSandboxRes{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	ctx, span := telemetry.StartIfTraced(ctx, "cubemaster.sandbox.delete")
	defer func() {
		span.SetAttributes(attribute.String(telemetry.AttrSandboxID, req.SandboxID))
		if p := recover(); p != nil {
			telemetry.EndWithCode(span, -1)
			panic(p)
		}
		code := -1
		if rsp != nil && rsp.Ret != nil {
			code = rsp.Ret.RetCode
		}
		telemetry.EndWithCode(span, code)
	}()
	if req.SandboxID == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide sandbox id"
		return
	}
	// Resolve before config-dependent work so invalid / ambiguous IDs fail fast.
	if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
		rsp.Ret = ret
		return
	}
	rsp.SandboxID = req.SandboxID

	destroyReq := &cubebox.DestroyCubeSandboxRequest{
		RequestID:   req.RequestID,
		SandboxID:   req.SandboxID,
		Annotations: req.Annotations,
	}

	if req.Annotations == nil {
		destroyReq.Annotations = make(map[string]string)
		destroyReq.Annotations[constants.CubeAnnotationsInsType] = req.InstanceType
	}
	reason := req.KillReason
	if reason == "" {
		reason = "request"
	}
	destroyReq.Annotations[constants.CubeAnnotationsKillReason] = reason
	collectMemoryOption(req, destroyReq)
	stampDestroyStorageBackend(ctx, req.SandboxID, destroyReq)
	if config.GetConfig().Common.CubeDestroyCheckFilter {

		if req.Filter == nil || req.Filter.LabelSelector == nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			rsp.Ret.RetMsg = "should provide filter label"
			return
		}
		destroyReq.Filter = &cubebox.CubeSandboxFilter{
			LabelSelector: req.Filter.LabelSelector,
			InstanceType:  req.InstanceType,
		}
	}
	if lifecyclePublisher.Enabled() {
		reason := req.KillReason
		if reason == "" {
			reason = webhook.KillReasonFromContext(ctx)
		}
		ctx = webhook.WithKillReason(ctx, reason)
	}
	t := &task.Task{
		BaseInfo: task.BaseInfo{
			InstanceType: req.InstanceType,
			SandboxID:    req.SandboxID,
		},
		Ctx:       ctx,
		RequestId: req.RequestID,
		TaskType:  task.DestroySandbox,
		Request:   destroyReq,
	}
	log.G(ctx).Warnf("async DestroySandbox:%+v", utils.InterfaceToString(req))
	defer func() {
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			log.G(t.Ctx).WithFields(map[string]interface{}{
				"RetCode": int64(rsp.Ret.RetCode),
			}).Errorf("async DestroySandbox_rsp fail:%+v", utils.InterfaceToString(rsp))
		} else {
			log.G(t.Ctx).Warnf("async DestroySandbox_rsp:%+v", utils.InterfaceToString(rsp))
		}
	}()
	if config.GetConfig().Common.MockCreateDirect {
		return
	}

	switch req.InstanceType {
	case cubebox.InstanceType_cubebox.String():
		if !dealScfSandbox(ctx, req, t) {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_NotFound)
			rsp.Ret.RetMsg = "no such sandbox"
			return
		}
		if req.Sync {
			if err := callCubelet(ctx, t.CallEp, destroyReq); err != nil {
				setSyncDestroyFailure(rsp, err)
			} else if lifecyclePublisher.Enabled() {
				lifecyclePublisher.PublishContext(ctx, webhook.TypeKilled, req.SandboxID, "", webhook.LifecycleFields{KillReason: webhook.KillReasonFromContext(ctx)})
			}
			return
		}
	default:
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		return
	}
	t.Ctx = log.WithLogger(ctx, log.G(ctx).WithFields(map[string]interface{}{"CalleeEndpoint": t.CallEp}))
	if err := task.AddAsyncTask(t); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterInternalError)
		rsp.Ret.RetMsg = err.Error()
	}
	return
}

func setSyncDestroyFailure(rsp *types.DeleteCubeSandboxRes, err error) {
	if status, ok := ret.FromError(err); ok && isDeleteAutoResumeBusinessCode(status.Code()) {
		rsp.Ret.RetCode = int(status.Code())
		rsp.Ret.RetMsg = status.Message()
		return
	}

	// Keep the existing sync-delete contract for every other failure, including
	// typed connection errors constructed by the Cubelet client wrapper.
	rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterInternalError)
	rsp.Ret.RetMsg = err.Error()
}

func isDeleteAutoResumeBusinessCode(code errorcode.ErrorCode) bool {
	switch code {
	case errorcode.ErrorCode_Conflict,
		errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid),
		errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskResumeFailed):
		return true
	default:
		return false
	}
}

func dealScfSandbox(ctx context.Context, req *types.DeleteCubeSandboxReq, t *task.Task) bool {
	host, proxyMap, ok := sandboxRoute(ctx, req.SandboxID)
	if !ok {
		// Paused sandboxes keep proxy normally; fall back to pausesnap node.
		if rec, err := pausesnap.GetBySandbox(ctx, req.SandboxID); err == nil && rec != nil && rec.NodeIP != "" {
			t.NodeID = rec.NodeID
			t.CallEp = cubelet.GetCubeletAddr(rec.NodeIP)
			return true
		}
		return false
	}
	t.NodeID = host.ID
	if proxyMap != nil && proxyMap.CreatedAt != "" {
		created, err := strconv.ParseInt(proxyMap.CreatedAt, 10, 64)
		if err == nil && created > 0 {
			rt := CubeLog.GetTraceInfo(ctx)
			rt.InstanceID = req.SandboxID

			tmpRt := rt.DeepCopy()
			tmpRt.RetCode = int64(errorcode.ErrorCode_Success)
			tmpRt.CalleeAction = "lifetime"
			tmpRt.Cost = time.Duration(time.Now().UnixNano()-created) * time.Nanosecond
			go CubeLog.Trace(tmpRt)
		}
	}

	t.CallEp = cubelet.GetCubeletAddr(host.IP)
	return true
}

func callCubelet(ctx context.Context, callEp string, req *cubebox.DestroyCubeSandboxRequest) error {
	return sandboxlock.WithLock(ctx, req.GetSandboxID(), sandboxlock.Options{
		Value: "delete",
		TTL:   sandboxlock.DeleteTTL,
	}, func(ctx context.Context) error {
		ctx = context.WithoutCancel(ctx)
		hostIP := strings.Split(callEp, ":")[0]
		_, nodeOK := localcache.GetNodesByIp(hostIP)
		handled, err := pausesnap.TryDeletePaused(ctx, req.GetRequestID(), req.GetSandboxID(), hostIP)
		if err != nil {
			log.G(ctx).Errorf("delete paused sandbox fail:%+v", err)
			return err
		}
		if !handled && nodeOK {
			if err := destroyRunningLocked(ctx, callEp, req); err != nil {
				return err
			}
		}
		return finishDestroyLocked(ctx, req.GetSandboxID(), hostIP)
	})
}

func destroyRunningLocked(ctx context.Context, endpoint string, req *cubebox.DestroyCubeSandboxRequest) error {
	if c, auto := ctx.Value(idleContextKey{}).(IdleCandidate); auto {
		// An older Cubelet must reject the unknown action, not ignore
		// optional preconditions on an otherwise valid Destroy request.
		req.Annotations[constants.CubeAnnotationsUpdateAction] = "idle_delete_running"
		rsp, err := cubelet.UpdateWithTimeout(ctx, endpoint, &cubebox.UpdateCubeSandboxRequest{
			RequestID: req.GetRequestID(), SandboxID: req.GetSandboxID(), Annotations: req.Annotations,
		}, 30*time.Second)
		if err != nil || rsp.GetRet() == nil || rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success || rsp.GetRequestID() != req.GetRequestID() || !c.confirmedBy(rsp.GetExtInfo()) || !idleMayCommit(ctx, c.SandboxID) {
			return fmt.Errorf("conditional Cubelet delete not confirmed")
		}
		volrefcount.ApplyFromExtInfo(ctx, rsp.GetExtInfo())
		return nil
	}
	rsp, err := cubelet.Destroy(ctx, endpoint, req)
	if err != nil {
		return err
	}
	// Explicit Destroy historically accepts the protobuf default OK code,
	// including an empty response. Conditional deletes never reach this path.
	if code := rsp.GetRet().GetRetCode(); code != cubeleterrorcode.ErrorCode_Success && code != cubeleterrorcode.ErrorCode_OK {
		return ret.Err(errorcode.MasterCode(code), rsp.GetRet().GetRetMsg())
	}
	volrefcount.ApplyFromExtInfo(ctx, rsp.GetExtInfo())
	return nil
}

func finishDestroyLocked(ctx context.Context, sandboxID, hostIP string) error {
	return finishDestroy(ctx, sandboxID, hostIP, false)
}

func finishDestroy(ctx context.Context, sandboxID, hostIP string, requireHooks bool) error {
	if err := localcache.DeleteSandboxProxyMap(ctx, sandboxID); err != nil {
		return ret.Errorf(errorcode.ErrorCode_MasterInternalError, "DeleteSandboxProxyMap failed: %s", err.Error())
	}
	purgeDeletedSandboxRoute(ctx, sandboxID, hostIP)
	localcache.TombstoneSandboxCache(sandboxID)
	if err := runAfterDestroySandboxSuccessHook(ctx, sandboxID); err != nil {
		if requireHooks {
			return err
		}
		log.G(ctx).Warnf("afterDestroySandboxSuccess hook failed: %v", err)
	}
	return nil
}

// ValidatePausedExpiry also services the final check from the source node.
// Do not trust a persisted IP, a process-local route or the caller's idea of
// the deadline. Paused routes keep ownership but must not be dialable.
func ValidatePausedExpiry(ctx context.Context, id, node, snap, policy, token string) error {
	if node == "" || snap == "" || policy == "" || !strings.HasPrefix(token, "idle-paused:") {
		return fmt.Errorf("invalid paused expiry authorization")
	}
	rows, err := lookupPolicies(ctx, []string{id})
	if err != nil {
		return err
	}
	p := rows[id]
	if p.SandboxID != id || p.PolicyID != policy || p.OnTimeout != "kill" || p.TimeoutSeconds < 0 {
		return fmt.Errorf("paused expiry policy changed")
	}
	r, err := pausesnap.GetBySandbox(ctx, id)
	if err != nil {
		return err
	}
	if r == nil || r.Status != pausesnap.StatusReady || r.NodeID != node || r.SnapshotID != snap || r.IdlePolicyID != policy || r.IdleKillDueAtMS == nil || *r.IdleKillDueAtMS <= 0 || *r.IdleKillDueAtMS > time.Now().UnixMilli() {
		return fmt.Errorf("paused expiry binding changed")
	}
	route, err := localcache.ReadPublishedRoute(id)
	if err != nil || route["HostID"] != node || hasDialFields(route) {
		return fmt.Errorf("paused route not confirmed")
	}
	if ctx.Err() != nil || !sandboxlock.HeldFor(id, token, 15*time.Second) {
		return fmt.Errorf("paused expiry lock no longer owned")
	}
	return nil
}

// A retry can find either Redis record already removed by an earlier partial
// cleanup. Only the durable receipt permits that absence; present records must
// still describe the same incarnation and must not publish dialable addresses.
func checkConfirmedPausedCleanup(ctx context.Context, d pausesnap.DueBinding, token string) error {
	r, err := pausesnap.GetBySandbox(ctx, d.SandboxID)
	if err != nil || !r.ExpiryCleanupConfirmed() || !d.Matches(r, time.Now().UnixMilli()) {
		return fmt.Errorf("paused cleanup receipt no longer current")
	}
	p, ok := getTimeoutProvider().(interface {
		CleanupPolicyID(context.Context, string) (string, error)
	})
	if !ok {
		return fmt.Errorf("cannot verify cleanup policy")
	}
	id, err := p.CleanupPolicyID(ctx, d.SandboxID)
	if err != nil || (id != "" && id != d.IdlePolicyID) {
		return fmt.Errorf("paused cleanup policy changed or unavailable")
	}
	route, err := localcache.ReadPublishedRoute(d.SandboxID)
	if err != nil || (len(route) != 0 && (route["HostID"] != d.NodeID || hasDialFields(route))) {
		return fmt.Errorf("paused cleanup route changed or unavailable")
	}
	if ctx.Err() != nil || !sandboxlock.HeldFor(d.SandboxID, token, 15*time.Second) {
		return fmt.Errorf("paused cleanup lock no longer owned")
	}
	return nil
}

func expirePausedSandbox(ctx context.Context, d pausesnap.DueBinding) error {
	return sandboxlock.WithLock(ctx, d.SandboxID, sandboxlock.Options{Value: "idle-paused", TTL: sandboxlock.DeleteTTL}, func(ctx context.Context) error {
		token := sandboxlock.Holder(ctx)
		check := func() error {
			return ValidatePausedExpiry(ctx, d.SandboxID, d.NodeID, d.SnapshotID, d.IdlePolicyID, token)
		}
		r, err := pausesnap.GetBySandbox(ctx, d.SandboxID)
		if err != nil || !d.Matches(r, time.Now().UnixMilli()) {
			return err
		}
		ip := ""
		if !r.ExpiryCleanupConfirmed() {
			if err := check(); err != nil {
				return err
			}
			ip, err = localcache.PublishedNodeIP(d.NodeID)
			if err != nil || net.ParseIP(ip) == nil {
				return fmt.Errorf("paused source endpoint unavailable")
			}
			if err := pausesnap.RemoveDueOnNode(ctx, d, r, ip); err != nil {
				return err
			}
			// The receipt is a fact about that generation, not permission to
			// clear any route or policy. Persist it before touching either.
			if !sandboxlock.HeldFor(d.SandboxID, token, 5*time.Second) {
				return fmt.Errorf("lost lock before recording paused cleanup receipt")
			}
			if err := pausesnap.ConfirmDueBinding(ctx, d); err != nil {
				return err
			}
		} else {
			if resolved, ipErr := localcache.PublishedNodeIP(d.NodeID); ipErr == nil && net.ParseIP(resolved) != nil {
				ip = resolved
			} else {
				ip = r.NodeIP
			}
		}
		if err := checkConfirmedPausedCleanup(ctx, d, token); err != nil {
			return err
		}
		if err := finishDestroy(ctx, d.SandboxID, ip, true); err != nil {
			return err
		}
		if !sandboxlock.HeldFor(d.SandboxID, token, 5*time.Second) {
			return fmt.Errorf("lost lock before finalizing paused cleanup")
		}
		if err := pausesnap.DeleteDueBinding(ctx, d); err != nil {
			return err
		}
		if lifecyclePublisher.Enabled() {
			lifecyclePublisher.PublishContext(ctx, webhook.TypeKilled, d.SandboxID, "", webhook.LifecycleFields{KillReason: "timeout"})
		}
		return nil
	})
}

// stampDestroyStorageBackend copies the sandbox's persisted CoW backend onto
// the Cubelet Destroy request so S3 sandboxes delete on the S3 Store.
func stampDestroyStorageBackend(ctx context.Context, sandboxID string, req *cubebox.DestroyCubeSandboxRequest) {
	if req == nil {
		return
	}
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	if strings.TrimSpace(req.Annotations[constants.CubeAnnotationStorageBackend]) != "" {
		return
	}
	spec, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil || spec == nil {
		return
	}
	if b, ok, err := constants.OptionalSnapshotBackend(spec.Backend); err == nil && ok {
		req.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
}
