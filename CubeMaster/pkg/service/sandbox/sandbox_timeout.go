// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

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
		}
		return
	}
	endAt := updateTimeout(ctx, req.SandboxID, int(req.Timeout), rsp.Ret)
	rsp.EndAt = endAt
	if lifecyclePublisher.Enabled() && req.Timeout >= 0 && rsp.EndAt > 0 {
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
	if lifecyclePublisher.Enabled() && rsp.EndAt > 0 {
		lifecyclePublisher.PublishContext(ctx, webhook.TypeUpdated, req.SandboxID, "", webhook.LifecycleFields{EndAtMS: rsp.EndAt})
	}
	return
}

// ensureMinimumRemaining is called while holding the sandbox lock. Query
// only the published node and reject replies for another policy revision.
func ensureMinimumRemaining(ctx context.Context, req *types.SetTimeoutRequest) (int64, error) {
	id := req.SandboxID
	rows, err := lookupPolicies(ctx, []string{id})
	if err != nil {
		return 0, err
	}
	p, ok := rows[id]
	if !ok {
		if m, canUpgrade := getTimeoutProvider().(idlePolicyMigrator); canUpgrade {
			if upgraded, upErr := m.UpgradeIdlePolicy(ctx, id); upErr == nil && upgraded.PolicyID != "" {
				p, ok = upgraded, true
			}
		}
	}
	if !ok {
		return 0, errors.New("current idle policy unavailable")
	}
	if _, err := pausesnap.GetBySandbox(ctx, id); !errors.Is(err, pausesnap.ErrNotFound) {
		return 0, errors.New("sandbox may be paused or transitioning")
	}
	route, err := localcache.ReadPublishedRoute(id)
	if err != nil || route["HostID"] == "" || !hasDialFields(route) {
		return 0, errors.New("current sandbox route unavailable")
	}
	if p.TimeoutSeconds == types.NeverTimeout {
		return 0, nil
	}
	if req.Timeout == types.NeverTimeout {
		// Removing a finite deadline can only extend the existing window.
		return getTimeoutProvider().RefreshTimeout(ctx, id, types.NeverTimeout)
	}
	windowMS := int64(p.TimeoutSeconds) * 1000
	wantMS := int64(req.Timeout) * 1000
	ip, err := localcache.PublishedNodeIP(route["HostID"])
	if err != nil || net.ParseIP(ip) == nil {
		return 0, errors.New("current node unavailable")
	}
	started := time.Now()
	out, err := cubelet.UpdateWithTimeout(ctx, cubelet.GetCubeletAddr(ip), &cubebox.UpdateCubeSandboxRequest{
		RequestID: req.RequestID, SandboxID: id, Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction: "idle_remaining", constants.CubeAnnotationsInsType: p.InstanceType,
			"cube.master.idle.node_id": route["HostID"], "cube.master.idle.policy_id": p.PolicyID,
		},
	}, 2*time.Second)
	if err != nil || out.GetRet() == nil || int(out.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
		return 0, errors.New("node did not confirm current idle policy")
	}
	ext := out.GetExtInfo()
	if string(ext["cube.master.idle.policy_id"]) != p.PolicyID {
		return 0, errors.New("node did not confirm current idle policy")
	}
	rttMS := time.Since(started).Milliseconds()

	// 1. Node returned remaining_ms from a matching cached policy.
	if rawRem := string(ext["cube.master.idle.remaining_ms"]); rawRem != "" {
		ms, err := strconv.ParseInt(rawRem, 10, 64)
		if err != nil || ms < 0 || ms > windowMS {
			return 0, errors.New("invalid remaining idle duration")
		}
		// Conservatively charge the entire round trip against the sampled
		// remaining duration; network delays must not overstate the guarantee.
		if ms-rttMS >= wantMS {
			return started.UnixMilli() + ms, nil
		}
		return getTimeoutProvider().RefreshTimeout(ctx, id, max(p.TimeoutSeconds, int(req.Timeout)))
	}

	// 2. Node returned on-demand live BPF tap_activity age (handles post-create
	//    and post-set_timeout/connect windows before background policy scan).
	if rawAge := string(ext["cube.master.idle.idle_age_ms"]); rawAge != "" {
		ageMS, err := strconv.ParseInt(rawAge, 10, 64)
		if err != nil || ageMS < 0 {
			return 0, errors.New("invalid idle age duration")
		}
		effectiveIdleMS := ageMS
		if p.CreatedAtMS > 0 {
			policyAgeMS := max(int64(0), started.UnixMilli()-p.CreatedAtMS)
			effectiveIdleMS = min(policyAgeMS, ageMS)
		}
		remMS := max(int64(0), windowMS-effectiveIdleMS)
		if remMS-rttMS >= wantMS {
			return started.UnixMilli() + remMS, nil
		}
		return getTimeoutProvider().RefreshTimeout(ctx, id, max(p.TimeoutSeconds, int(req.Timeout)))
	}

	// 3. Node has CUBE_IDLE_OBSERVATION_READY=false (default): degrade gracefully
	//    using the authoritative policy deadline floor instead of returning 503.
	if string(ext["cube.master.idle.observation_ready"]) == "false" {
		if p.CreatedAtMS > 0 {
			policyAgeMS := max(int64(0), started.UnixMilli()-p.CreatedAtMS)
			remMS := max(int64(0), windowMS-policyAgeMS)
			if remMS >= wantMS {
				return p.CreatedAtMS + windowMS, nil
			}
		}
		return getTimeoutProvider().RefreshTimeout(ctx, id, max(p.TimeoutSeconds, int(req.Timeout)))
	}

	return 0, errors.New("invalid remaining idle duration")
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
		if rec != nil && (rec.ExpiryCleanupConfirmed() || rec.Status == pausesnap.StatusResuming) {
			// A dispatched resume or an acknowledged delete can outlive the
			// original lock. Preserve its policy until Master settles the operation.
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
		if rec == nil || rec.Status != pausesnap.StatusReady {
			return nil
		}
		rows, err := lookupPolicies(ctx, []string{sandboxID})
		if err != nil {
			return err
		}
		pol := rows[sandboxID]
		var due *int64
		if pol.OnTimeout == "kill" && seconds >= 0 {
			due = &endAt
		}
		return pausesnap.SetIdleExpiry(ctx, sandboxID, rec.SnapshotID, pol.PolicyID, due)
	})
	if err != nil {
		applyLifecycleLockError(&types.Res{Ret: result}, err)
		return 0
	}
	return endAt
}

func rebaseResumePolicy(ctx context.Context, req *types.UpdateRequest) error {
	p := getTimeoutProvider()
	dp, ok := p.(deadlineProvider)
	if !ok {
		return errors.New("idle policy store unavailable")
	}
	rows, err := dp.LookupDeadlines(ctx, []string{req.SandboxID})
	if err != nil {
		return err
	}
	row := rows[req.SandboxID]
	if !row.Found || row.TimeoutSeconds == nil || *row.TimeoutSeconds < types.NeverTimeout {
		return errors.New("idle policy not found")
	}
	seconds := *row.TimeoutSeconds
	if req.Timeout != nil && *req.Timeout != 0 {
		// A real resume always rebases the clock. Connect must not replace
		// an infinite or longer stored window with a shorter request.
		if !req.MinimumRemaining || *req.Timeout == types.NeverTimeout || (seconds != types.NeverTimeout && *req.Timeout > seconds) {
			seconds = *req.Timeout
		}
	}
	_, err = p.RefreshTimeout(ctx, req.SandboxID, seconds)
	return err
}
