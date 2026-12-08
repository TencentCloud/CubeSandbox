// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxid"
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
	if sandboxid.IsFullID(req.SandboxID) {
		// Destroy also repairs persisted state after the live routing entry has
		// disappeared. Resolve the exact ID's route below, not via a live scan.
		req.SandboxID = strings.ToLower(req.SandboxID)
	} else if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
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
		found, routeErr := dealScfSandbox(ctx, req, t)
		if routeErr != nil {
			if status, ok := ret.FromError(routeErr); !req.Sync && ok {
				rsp.Ret.RetCode = int(status.Code())
				rsp.Ret.RetMsg = status.Message()
			} else {
				setSyncDestroyFailure(rsp, routeErr)
			}
			return
		}
		if !found {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_NotFound)
			rsp.Ret.RetMsg = "no such sandbox"
			return
		}
		if req.Sync {
			if err := callCubelet(ctx, t.NodeID, t.CallEp, destroyReq); err != nil {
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

func dealScfSandbox(ctx context.Context, req *types.DeleteCubeSandboxReq, t *task.Task) (bool, error) {
	host, proxyMap, ok := sandboxRoute(ctx, req.SandboxID)
	if !ok {
		// Paused sandboxes keep proxy normally; fall back to pausesnap node.
		if rec, err := pausesnap.GetBySandbox(ctx, req.SandboxID); err == nil && rec != nil && rec.NodeIP != "" {
			t.NodeID = rec.NodeID
			t.CallEp = cubelet.GetCubeletAddr(rec.NodeIP)
			return true, nil
		}
		_, err := sandboxspec.GetHostIP(ctx, req.SandboxID)
		if errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) {
			return false, nil
		}
		if err != nil && !errors.Is(err, sandboxspec.ErrSandboxSpecNoDestroyRoute) {
			return false, err
		}
		// A create-time host cannot authorize destruction after a cross-node resume.
		return false, ret.Err(errorcode.ErrorCode_CubeletUnHealthy, "sandbox route is unavailable; reconcile the owning worker before retrying destroy")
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
	return true, nil
}

func callCubelet(ctx context.Context, nodeID, callEp string, req *cubebox.DestroyCubeSandboxRequest) error {
	sandboxID := req.GetSandboxID()
	return sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{
		Value: "delete",
		TTL:   sandboxlock.DeleteTTL,
	}, func(ctx context.Context) error {
		ctx = context.WithoutCancel(ctx)
		// The pre-lock route may be stale; re-resolve under the lock.
		authHostID, authHostIP := authoritativeDestroyHost(ctx, sandboxID, nodeID, callEp)
		callEp = cubelet.GetCubeletAddr(authHostIP)
		_, nodeOK := localcache.LookupNode(authHostID, authHostIP)

		// One pause-record read serves the destroy and remnant checks.
		pauseRec, recErr := pausesnap.GetBySandbox(ctx, sandboxID)
		if recErr != nil && !errors.Is(recErr, pausesnap.ErrNotFound) {
			return recErr
		}
		// Destroy any remnant before deleting the pause record so a failure can be retried.
		if pauseRec != nil && strings.TrimSpace(pauseRec.SnapshotID) != "" {
			if err := pausesnap.DestroyCrossNodeRemnant(ctx, req, pauseRec, authHostID, authHostIP); err != nil {
				log.G(ctx).Errorf("delete: cross-node resume remnant sandbox=%s: %v", sandboxID, err)
				return ret.Errorf(errorcode.ErrorCode_MasterInternalError,
					"cross-node resume remnant cleanup failed: %s", err.Error())
			}
		}
		handled, err := pausesnap.TryDeletePausedWithRecord(
			ctx, req.GetRequestID(), sandboxID, authHostIP, pauseRec)
		if err != nil {
			log.G(ctx).Errorf("delete paused sandbox fail:%+v", err)
			return err
		}
		if !handled && !nodeOK {
			return ret.Err(errorcode.ErrorCode_CubeletUnHealthy, "destroy worker is unavailable; cleanup is not confirmed")
		}
		if !handled && nodeOK {
			rsp, err := cubelet.Destroy(ctx, callEp, req)
			defer func() {
				if log.IsDebug() {
					log.G(ctx).Debugf("Destroy_rsp:%+v", utils.InterfaceToString(rsp))
				}
			}()

			if err != nil {
				log.G(ctx).Errorf("Destroy fail:%+v", err)
				return err
			}
			if rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success &&
				rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_OK {
				log.G(ctx).Errorf("Destroy error:%+v", rsp)
				return ret.Err(errorcode.MasterCode(rsp.GetRet().GetRetCode()), rsp.GetRet().GetRetMsg())
			}
			// Apply any node-level volume ref-count transitions (1→0) reported by
			// Cubelet so the volume DB releases the reference held by this node.
			volrefcount.ApplyFromExtInfo(ctx, rsp.GetExtInfo())
		}

		// Keep the durable route until metadata cleanup succeeds, so an error
		// can be retried without losing the only route to the owning worker.
		if err := runAfterDestroySandboxSuccessHook(ctx, sandboxID); err != nil {
			return ret.Errorf(errorcode.ErrorCode_MasterInternalError, "after-destroy cleanup failed: %s", err.Error())
		}
		err = localcache.DeleteSandboxProxyMap(ctx, sandboxID)
		if err != nil {
			log.G(ctx).Errorf("DeleteSandboxProxyMap:%+v", err)
			return ret.Errorf(errorcode.ErrorCode_MasterInternalError, "DeleteSandboxProxyMap failed: %s", err.Error())
		}
		purgeDeletedSandboxRoute(ctx, sandboxID, authHostIP)
		localcache.TombstoneSandboxCache(sandboxID)

		return nil
	})
}

// authoritativeDestroyHost returns the node a delete must contact now.
func authoritativeDestroyHost(ctx context.Context, sandboxID, nodeID, callEp string) (hostID, hostIP string) {
	res := sandboxRouteAuthoritative(ctx, sandboxID)
	if res.Source == routeSourceStaleFallback {
		log.G(ctx).Warnf("delete: sandbox=%s proxy map read degraded, using the local route", sandboxID)
	}
	if res.Host.IP != "" {
		hostID, hostIP = strings.TrimSpace(res.Host.ID), strings.TrimSpace(res.Host.IP)
	} else {
		// No authoritative route: keep the pre-lock resolution.
		hostID = strings.TrimSpace(nodeID)
		hostIP = strings.Split(callEp, ":")[0]
	}
	return localcache.ResolveNodeIdentity(hostID, hostIP)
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
