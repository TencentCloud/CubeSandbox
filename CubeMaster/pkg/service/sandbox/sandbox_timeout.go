// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// SetTimeout implements POST /cube/sandbox/timeout. It is the master-side
// counterpart of CubeAPI's SetTimeoutRequest -> SetTimeoutResponse.
func SetTimeout(ctx context.Context, req *types.SetTimeoutRequest) (rsp *types.SetTimeoutRes) {
	rsp = &types.SetTimeoutRes{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	defer func() {
		logger := log.G(ctx).WithFields(map[string]interface{}{
			"RequestId": req.RequestID,
			"RetCode":   int64(rsp.Ret.RetCode),
		})
		logger.Infof("SetTimeout:%+v", utils.InterfaceToString(req))
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			logger.Errorf("SetTimeout fail:%+v", utils.InterfaceToString(rsp))
		}
	}()

	if req.SandboxID == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide sandboxID"
		return
	}
	if req.Timeout < -1 {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "timeout must be >= -1 (use -1 for never timeout)"
		return
	}
	if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
		rsp.Ret = ret
		return
	}

	if _, ok := SandboxHostIP(ctx, req.SandboxID); !ok {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_NotFound)
		rsp.Ret.RetMsg = "sandbox not found"
		return
	}

	if req.MinimumRemaining {
		if req.Timeout == 0 {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			rsp.Ret.RetMsg = "minimum_remaining requires a positive timeout or -1"
			return
		}
		err := sandboxlock.WithLock(ctx, req.SandboxID, sandboxlock.Options{Value: "connect"}, func(ctx context.Context) error {
			var err error
			rsp.EndAt, err = ensureMinimumRemaining(ctx, req)
			return err
		})
		if err != nil {
			applyLifecycleLockError(&types.Res{Ret: rsp.Ret}, err)
		} else if lifecyclePublisher.EnabledFor(webhook.TypeUpdated) && req.Timeout >= 0 && rsp.EndAt > 0 {
			lifecyclePublisher.PublishContext(ctx, webhook.TypeUpdated, req.SandboxID, "", webhook.LifecycleFields{EndAtMS: rsp.EndAt})
		}
		return
	}
	endAt := updateTimeout(ctx, req.SandboxID, int(req.Timeout), rsp.Ret)
	rsp.EndAt = endAt
	if lifecyclePublisher.EnabledFor(webhook.TypeUpdated) && req.Timeout >= 0 && rsp.EndAt > 0 {
		lifecyclePublisher.PublishContext(ctx, webhook.TypeUpdated, req.SandboxID, "", webhook.LifecycleFields{EndAtMS: rsp.EndAt})
	}
	return
}

// Refresh implements POST /cube/sandbox/refresh. Semantically identical to
// SetTimeout: refresh(d) rebases the idle clock and sets TimeoutSeconds = d.
func Refresh(ctx context.Context, req *types.RefreshSandboxRequest) (rsp *types.RefreshSandboxRes) {
	rsp = &types.RefreshSandboxRes{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	defer func() {
		logger := log.G(ctx).WithFields(map[string]interface{}{
			"RequestId": req.RequestID,
			"RetCode":   int64(rsp.Ret.RetCode),
		})
		logger.Infof("RefreshSandbox:%+v", utils.InterfaceToString(req))
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			logger.Errorf("RefreshSandbox fail:%+v", utils.InterfaceToString(rsp))
		}
	}()

	if req.SandboxID == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide sandboxID"
		return
	}
	if req.Duration <= 0 {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "duration must be positive (seconds)"
		return
	}
	if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
		rsp.Ret = ret
		return
	}

	if _, ok := SandboxHostIP(ctx, req.SandboxID); !ok {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_NotFound)
		rsp.Ret.RetMsg = "sandbox not found"
		return
	}

	endAt := updateTimeout(ctx, req.SandboxID, int(req.Duration), rsp.Ret)
	rsp.EndAt = endAt
	if lifecyclePublisher.EnabledFor(webhook.TypeUpdated) && rsp.EndAt > 0 {
		lifecyclePublisher.PublishContext(ctx, webhook.TypeUpdated, req.SandboxID, "", webhook.LifecycleFields{EndAtMS: rsp.EndAt})
	}
	return
}

// ensureMinimumRemaining is called while holding the sandbox lock. It never
// shortens an existing running timeout: NEVER_TIMEOUT stays unchanged, and any
// finite policy refreshes to NeverTimeout or max(stored, requested) and pushes
// idle_sync to Cubelet.
func ensureMinimumRemaining(ctx context.Context, req *types.SetTimeoutRequest) (int64, error) {
	id := req.SandboxID
	rows, err := lookupPolicies(ctx, []string{id})
	if err != nil {
		return 0, err
	}
	p, ok := rows[id]
	if !ok {
		if tp := getTimeoutProvider(); tp != nil {
			if upgraded, upErr := tp.UpgradeIdlePolicy(ctx, id); upErr == nil && upgraded.PolicyID != "" {
				p, ok = upgraded, true
			}
		}
	}
	if !ok {
		return 0, errors.New("current idle policy unavailable")
	}
	_, err = pausesnap.GetBySandbox(ctx, id)
	if !errors.Is(err, pausesnap.ErrNotFound) {
		// The binding may be left over: a Pause whose outcome Master did not
		// learn, or a Resume that could not delete it. Reconcile it against
		// the node, as Pause does, before refusing.
		hostIP, _ := SandboxHostIP(ctx, id)
		reconcileExistingPauseBindingBeforePause(ctx, &types.UpdateRequest{RequestID: req.RequestID, SandboxID: id}, hostIP)
		_, err = pausesnap.GetBySandbox(ctx, id)
	}
	if !errors.Is(err, pausesnap.ErrNotFound) {
		return 0, errors.New("sandbox may be paused or transitioning")
	}
	route, err := localcache.ReadPublishedRoute(id)
	if err != nil || route["HostID"] == "" || !hasDialFields(route) {
		return 0, errors.New("current sandbox route unavailable")
	}
	if p.TimeoutSeconds == types.NeverTimeout {
		return 0, nil
	}
	ip, err := localcache.PublishedNodeIP(route["HostID"])
	if err != nil || net.ParseIP(ip) == nil {
		return 0, errors.New("current node unavailable")
	}
	nextWindow := types.NeverTimeout
	if req.Timeout != types.NeverTimeout {
		nextWindow = max(p.TimeoutSeconds, int(req.Timeout))
	}
	endAt, err := getTimeoutProvider().RefreshTimeout(ctx, id, nextWindow)
	if err == nil {
		syncNodeIdleTimerFromStore(ctx, id, route["HostID"], ip, p.InstanceType)
	}
	return endAt, err
}

func syncNodeIdleTimerFromStore(ctx context.Context, sandboxID, nodeID, nodeIP, instanceType string) {
	rows, err := lookupPolicies(ctx, []string{sandboxID})
	if err != nil {
		return
	}
	pol, ok := rows[sandboxID]
	if !ok || pol.PolicyID == "" {
		return
	}
	if instanceType == "" {
		instanceType = pol.InstanceType
	}
	_ = syncNodeIdleTimer(ctx, sandboxID, nodeID, nodeIP, instanceType, pol.PolicyID, pol.TimeoutSeconds)
}

func syncNodeIdleTimer(ctx context.Context, sandboxID, nodeID, nodeIP, instanceType, policyID string, timeoutSeconds int) error {
	if sandboxID == "" || nodeID == "" || net.ParseIP(nodeIP) == nil || policyID == "" {
		return nil
	}
	if instanceType == "" {
		instanceType = cubebox.InstanceType_cubebox.String()
	}
	ep := cubelet.GetCubeletAddr(nodeIP)
	req := &cubebox.UpdateCubeSandboxRequest{
		SandboxID: sandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction: "idle_sync",
			constants.CubeAnnotationsInsType:      instanceType,
			idleAnnoNodeID:                        nodeID,
			idleAnnoPolicyID:                      policyID,
			idleAnnoTimeoutSeconds:                strconv.Itoa(timeoutSeconds),
		},
	}
	var lastErr error
	var lastCode int32
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			delay := time.Duration(attempt) * 100 * time.Millisecond
			select {
			case <-ctx.Done():
				log.G(ctx).Warnf("idle_sync push canceled sandbox=%s node=%s policy=%s timeout=%d: %v",
					sandboxID, nodeID, policyID, timeoutSeconds, ctx.Err())
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		req.RequestID = uuid.NewString()
		rsp, err := cubelet.UpdateWithTimeout(ctx, ep, req, 2*time.Second)
		if err == nil && rsp.GetRet() != nil {
			code := rsp.GetRet().GetRetCode()
			if int(code) == int(errorcode.ErrorCode_Success) {
				return nil
			}
			// Older nodes do not implement idle_sync; do not retry or fail SetTimeout.
			if code == cubeleterrorcode.ErrorCode_InvalidParamFormat {
				log.G(ctx).Infof("idle_sync unsupported by node; skipping sandbox=%s node=%s policy=%s timeout=%d",
					sandboxID, nodeID, policyID, timeoutSeconds)
				return nil
			}
			lastCode = int32(code)
		}
		lastErr = err
	}
	log.G(ctx).Warnf("idle_sync push failed after retries sandbox=%s node=%s policy=%s timeout=%d code=%d err=%v",
		sandboxID, nodeID, policyID, timeoutSeconds, lastCode, lastErr)
	return fmt.Errorf("idle_sync push failed (code=%d): %v", lastCode, lastErr)
}

func updateTimeout(ctx context.Context, sandboxID string, seconds int, result *types.Ret) int64 {
	var endAt int64
	err := sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{Value: "timeout"}, func(ctx context.Context) error {
		p := getTimeoutProvider()
		if p == nil {
			return errors.New("idle policy store unavailable")
		}
		rec, err := pausesnap.GetBySandbox(ctx, sandboxID)
		if err != nil && !errors.Is(err, pausesnap.ErrNotFound) {
			return err
		}
		if rec != nil && rec.Status == pausesnap.StatusResuming {
			// A dispatched resume can outlive the original lock. Preserve its
			// policy until Master settles the operation.
			result.RetCode = int(errorcode.ErrorCode_Conflict)
			result.RetMsg = "paused sandbox lifecycle operation is being finalized"
			return nil
		}
		endAt, err = p.RefreshTimeout(ctx, sandboxID, seconds)
		if err != nil {
			return err
		}
		if seconds == types.NeverTimeout {
			endAt = 0
		} else if endAt <= 0 {
			return errors.New("idle policy store did not confirm a finite deadline")
		}
		if rec == nil {
			// Running sandbox: push the new timer window to Cubelet. Surface
			// sync failures for finite windows so retries remain idempotent and
			// Cubelet cannot stay stuck on an older -1 or longer timer.
			if rows, polErr := lookupPolicies(ctx, []string{sandboxID}); polErr == nil {
				if pol, ok := rows[sandboxID]; ok && pol.PolicyID != "" {
					if route, routeErr := localcache.ReadPublishedRoute(sandboxID); routeErr == nil && route["HostID"] != "" && hasDialFields(route) {
						if ip, ipErr := localcache.PublishedNodeIP(route["HostID"]); ipErr == nil && net.ParseIP(ip) != nil {
							if syncErr := syncNodeIdleTimer(ctx, sandboxID, route["HostID"], ip, pol.InstanceType, pol.PolicyID, pol.TimeoutSeconds); syncErr != nil && seconds >= 0 {
								return syncErr
							}
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		applyLifecycleLockError(&types.Res{Ret: result}, err)
		return 0
	}
	return endAt
}

func resolveResumeTimeoutSeconds(ctx context.Context, req *types.UpdateRequest) (int, error) {
	p := getTimeoutProvider()
	if p == nil {
		return 0, errors.New("idle policy store unavailable")
	}
	rows, err := p.LookupDeadlines(ctx, []string{req.SandboxID})
	if err != nil {
		return 0, err
	}
	row := rows[req.SandboxID]
	if !row.Found || row.TimeoutSeconds == nil || *row.TimeoutSeconds < types.NeverTimeout {
		return 0, errors.New("idle policy not found")
	}
	seconds := *row.TimeoutSeconds
	if req.Timeout != nil && *req.Timeout != 0 {
		// A real resume always rebases the clock. Connect must not replace
		// an infinite or longer stored window with a shorter request.
		if !req.MinimumRemaining || *req.Timeout == types.NeverTimeout || (seconds != types.NeverTimeout && *req.Timeout > seconds) {
			seconds = *req.Timeout
		}
	}
	return seconds, nil
}

func rebaseResumePolicy(ctx context.Context, req *types.UpdateRequest) error {
	seconds, err := resolveResumeTimeoutSeconds(ctx, req)
	if err != nil {
		return err
	}
	_, err = getTimeoutProvider().RefreshTimeout(ctx, req.SandboxID, seconds)
	return err
}
