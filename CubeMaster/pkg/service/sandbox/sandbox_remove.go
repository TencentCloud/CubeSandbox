// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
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

	// Delete is addressed by sandbox ID, so the pool recorded for the sandbox
	// wins over the caller's hint. The HTTP layer fills an unspecified value
	// with the product default, which would otherwise route a sandbox from a
	// dedicated pool (for example cubebox-kvm) through the wrong pool in the
	// destroy filter and task.
	spec := loadSandboxSpecForDestroy(ctx, req.SandboxID)
	req.InstanceType = resolveDestroyInstanceType(req.InstanceType, spec)

	destroyReq := &cubebox.DestroyCubeSandboxRequest{
		RequestID:   req.RequestID,
		SandboxID:   req.SandboxID,
		Annotations: destroyBaseAnnotations(req.Annotations, req.InstanceType),
	}
	reason := req.KillReason
	if reason == "" {
		reason = "request"
	}
	destroyReq.Annotations[constants.CubeAnnotationsKillReason] = reason
	collectMemoryOption(req, destroyReq)
	stampDestroyStorageBackend(spec, destroyReq)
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

	// Instance type is a scheduling pool; the cubebox-kvm pool still runs the
	// cubebox product and uses the same destroy path.
	if !constants.IsCubeboxProductInstanceType(req.InstanceType) {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		return
	}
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
	var hostIP string
	if v := localcache.GetSandboxCache(req.SandboxID); v != nil {
		hostIP = v.HostIP
		t.NodeID = v.HostID
	} else {
		proxyMap, ok := localcache.GetSandboxProxyMap(ctx, req.SandboxID)
		if !ok {
			// Paused sandboxes keep proxy normally; fall back to pausesnap node.
			if rec, err := pausesnap.GetBySandbox(ctx, req.SandboxID); err == nil && rec != nil && rec.NodeIP != "" {
				t.NodeID = rec.NodeID
				t.CallEp = cubelet.GetCubeletAddr(rec.NodeIP)
				return true
			}
			return false
		}
		hostIP = proxyMap.HostIP
		t.NodeID = proxyMap.HostID
		if proxyMap.CreatedAt != "" {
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
	}

	t.CallEp = cubelet.GetCubeletAddr(hostIP)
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

		err = localcache.DeleteSandboxProxyMap(ctx, req.GetSandboxID())
		if err != nil {
			log.G(ctx).Errorf("DeleteSandboxProxyMap:%+v", err)
			return ret.Errorf(errorcode.ErrorCode_MasterInternalError, "DeleteSandboxProxyMap failed: %s", err.Error())
		}
		localcache.DeleteSandboxCache(req.GetSandboxID())
		if err := runAfterDestroySandboxSuccessHook(ctx, req.GetSandboxID()); err != nil {
			log.G(ctx).Warnf("afterDestroySandboxSuccess hook failed: %v", err)
		}

		return nil
	})
}

// destroyBaseAnnotations copies the caller's annotations and stamps the
// Cubelet-facing product instance type, so a scheduling-pool name can never
// cross the RPC boundary even when the caller supplies its own annotations.
// The caller's map is never mutated.
func destroyBaseAnnotations(annotations map[string]string, instanceType string) map[string]string {
	out := make(map[string]string, len(annotations)+1)
	for key, value := range annotations {
		out[key] = value
	}
	out[constants.CubeAnnotationsInsType] = constants.CubeletProductInstanceType(instanceType)
	return out
}

// loadSandboxSpecForDestroy reads the persisted create spec that supplies the
// sandbox's pool and storage backend. Best effort: destroy still proceeds from
// the caller's values when the spec store is unavailable.
func loadSandboxSpecForDestroy(ctx context.Context, sandboxID string) *types.CreateCubeSandboxReq {
	if strings.TrimSpace(sandboxID) == "" {
		return nil
	}
	spec, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil {
		return nil
	}
	return spec
}

// resolveDestroyInstanceType prefers the sandbox's persisted pool over the
// caller's hint, then falls back to the product default. Instance type is a
// scheduling partition, and a delete addressed by sandbox ID must use the pool
// the sandbox actually lives in.
func resolveDestroyInstanceType(requested string, spec *types.CreateCubeSandboxReq) string {
	if spec != nil {
		if v := strings.TrimSpace(spec.InstanceType); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(requested); v != "" {
		return v
	}
	return constants.CubeboxInstanceType
}

// stampDestroyStorageBackend copies the sandbox's persisted CoW backend onto
// the Cubelet Destroy request so S3 sandboxes delete on the S3 Store.
func stampDestroyStorageBackend(spec *types.CreateCubeSandboxReq, req *cubebox.DestroyCubeSandboxRequest) {
	if req == nil || spec == nil {
		return
	}
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	if strings.TrimSpace(req.Annotations[constants.CubeAnnotationStorageBackend]) != "" {
		return
	}
	if b, ok, err := constants.OptionalSnapshotBackend(spec.Backend); err == nil && ok {
		req.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
}
