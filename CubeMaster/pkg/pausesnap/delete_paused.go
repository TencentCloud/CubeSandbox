// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pausesnap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

var (
	destroyOnCubelet         = cubelet.Destroy
	cleanupTemplateOnCubelet = cubelet.CleanupTemplate
	cubeletAddr              = cubelet.GetCubeletAddr
)

var updatePausedOnCubelet = cubelet.UpdateWithTimeout

// RemoveDueOnNode asks the source node to remove this exact snapshot and its
// PAUSED tombstone in one lifecycle critical section. An older Cubelet rejects
// the unknown action: never use an ordinary Destroy with optional conditions.
// The caller holds the per-sandbox lock and controls the Master-side commit.
func RemoveDueOnNode(ctx context.Context, d DueBinding, rec *Record, ip string) error {
	if !d.Matches(rec, time.Now().UnixMilli()) || rec.Status != StatusReady || ip == "" {
		return errors.New("invalid paused expiry request")
	}
	const snapKey = "cube.master.idle.snapshot_id"
	req := &cubebox.UpdateCubeSandboxRequest{
		RequestID: uuid.NewString(), SandboxID: d.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction:  "idle_delete_paused",
			constants.CubeAnnotationsInsType:       rec.InstanceType,
			constants.CubeAnnotationStorageBackend: rec.Backend,
			"cube.master.idle.node_id":             d.NodeID,
			"cube.master.idle.policy_id":           d.IdlePolicyID,
			snapKey:                                d.SnapshotID,
		},
	}
	rsp, err := updatePausedOnCubelet(ctx, cubeletAddr(ip), req, 30*time.Second)
	if err != nil {
		return fmt.Errorf("conditional paused delete: %w", err)
	}
	if rsp.GetRet() == nil || rsp.GetRequestID() != req.RequestID || string(rsp.GetExtInfo()[snapKey]) != d.SnapshotID ||
		string(rsp.GetExtInfo()["cube.master.idle.policy_id"]) != d.IdlePolicyID {
		return errors.New("unconfirmed conditional paused delete")
	}
	if code := rsp.GetRet().GetRetCode(); code != cubeleterrorcode.ErrorCode_OK && code != cubeleterrorcode.ErrorCode_Success {
		return fmt.Errorf("conditional paused delete returned %s", code)
	}
	return nil
}

// TryDeletePaused handles Delete of a sandbox that has a pause-snapshot binding.
//
// READY: Pause succeeded, shim already reaped. Only the CubeBox tombstone
// remains — delete_tombstone + CleanupTemplate.
//
// FAILED / CREATING: Pause died halfway, shim is still alive. Do not use
// tombstone — full Destroy kills the shim, then CleanupTemplate drops the
// half-finished pause snap.
//
// DELETE_FAILED: an earlier Delete already reaped the shim and only the node
// package cleanup failed, so this is a retry of that cleanup.
//
// Returns handled=false when there is no pause binding (caller should Destroy).
func TryDeletePaused(ctx context.Context, requestID, sandboxID, hostIP string) (handled bool, err error) {
	sandboxID = strings.TrimSpace(sandboxID)
	hostIP = strings.TrimSpace(hostIP)
	if sandboxID == "" {
		return false, nil
	}
	rec, err := GetBySandbox(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if rec == nil || strings.TrimSpace(rec.SnapshotID) == "" {
		return true, errors.New("cannot verify pause binding for delete")
	}
	// Allow known states including an interrupted RESUMING binding (caller holds
	// the per-sandbox delete lock, so no active resume holds it). Reject unknown
	// future states and EXPIRY_CONFIRMED (owned by paused expiry cleanup).
	statusUpper := strings.ToUpper(strings.TrimSpace(rec.Status))
	switch statusUpper {
	case StatusReady, StatusDeleteFailed, StatusCreating, StatusFailed, StatusResuming:
	default:
		return true, ret.Errorf(errorcode.ErrorCode_Conflict, "cannot delete sandbox with pause binding status %q", rec.Status)
	}
	if ip := strings.TrimSpace(rec.NodeIP); ip != "" {
		hostIP = ip
	}
	if hostIP == "" {
		return true, fmt.Errorf("pause snapshot %s has no source node for sandbox %s", rec.SnapshotID, sandboxID)
	}

	// If an interrupted cross-node resume dispatched Create to a peer node,
	// destroy any started instance there before tearing down origin state.
	if statusUpper == StatusResuming {
		if dispatch, ok := ParseResumeMarker(rec.LastError); ok && dispatch.NodeIP != "" {
			targetIP := localcache.ResolveNodeIP(dispatch.NodeID, dispatch.NodeIP)
			if targetIP != "" && targetIP != hostIP {
				if err := destroyFailedPauseSandbox(ctx, cubeletAddr(targetIP), requestID, sandboxID, targetIP); err != nil {
					return true, err
				}
			}
		}
	}

	addr := cubeletAddr(hostIP)
	if isShimGonePauseSnapshot(rec.Status) {
		if err := destroyPausedTombstone(ctx, addr, requestID, sandboxID, hostIP); err != nil {
			return true, err
		}
	} else if err := destroyFailedPauseSandbox(ctx, addr, requestID, sandboxID, hostIP); err != nil {
		return true, err
	}

	if err := cleanupPauseSnapshotOnCubelet(ctx, addr, requestID, rec.SnapshotID, rec.Backend); err != nil {
		// The shim is gone but the package survived. Dropping the binding here
		// would leave an unnamed package on the node that nothing points at,
		// so keep it and say why in the row.
		MarkDeleteFailed(ctx, sandboxID, rec.SnapshotID, err.Error())
		return true, err
	}
	if err := DeleteObservedBinding(ctx, rec); err != nil {
		if errors.Is(err, ErrNotFound) {
			return true, ret.Err(errorcode.ErrorCode_Conflict, "pause binding changed before delete completed")
		}
		log.G(ctx).Warnf("delete pause snap meta %s after cleanup: %v", rec.SnapshotID, err)
	}
	return true, nil
}

// DeleteObservedBinding rechecks the binding status after a potentially slow
// node operation so a stale observation cannot remove a newer generation or an
// EXPIRY_CONFIRMED row. Callers holding the delete lock may remove an
// interrupted RESUMING row once target and origin cleanup succeed.
func DeleteObservedBinding(ctx context.Context, r *Record) error {
	if r == nil || r.SnapshotID == "" || r.SandboxID == "" {
		return ErrNotFound
	}
	switch strings.ToUpper(strings.TrimSpace(r.Status)) {
	case StatusReady, StatusCreating, StatusFailed, StatusDeleteFailed, StatusResuming:
	default:
		return ErrNotFound
	}
	db := getDB()
	if db == nil {
		return ErrNotReady
	}
	res := db.WithContext(ctx).Where("snapshot_id = ? AND sandbox_id = ? AND status = ?", r.SnapshotID, r.SandboxID, r.Status).
		Delete(&models.PauseSnapshotRecord{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// isShimGonePauseSnapshot reports whether the sandbox process is already
// reaped, i.e. Delete only has a CubeBox tombstone to remove. That is true
// after a completed Pause and after a Delete that got past Destroy and only
// failed on node cleanup.
func isShimGonePauseSnapshot(status string) bool {
	status = strings.TrimSpace(status)
	return strings.EqualFold(status, statusReady) || strings.EqualFold(status, statusDeleteFailed)
}

// DropPausedTombstone removes the PAUSED CubeBox row origin still holds after
// a cross-node Resume. Same-node Resume must not call this — Create already
// replaced the tombstone. The pause package is CleanupPauseSnapshot's job.
//
// Contact only the origin Cubelet: the sandbox on the target still owns its
// route and idle policy.
func DropPausedTombstone(ctx context.Context, requestID, sandboxID, originIP string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	originIP = strings.TrimSpace(originIP)
	if sandboxID == "" || originIP == "" {
		return nil
	}
	return destroyPausedTombstone(ctx, cubeletAddr(originIP), requestID, sandboxID, originIP)
}

// CleanupPauseSnapshot removes a pause package from nodeIP. Resume calls this
// after the sandbox has its own disks: same-node on the resume host, cross-node
// on origin. Missing objects are Cubelet's problem to treat as cleaned.
func CleanupPauseSnapshot(ctx context.Context, requestID, nodeIP, snapshotID, backend string) error {
	nodeIP = strings.TrimSpace(nodeIP)
	snapshotID = strings.TrimSpace(snapshotID)
	if nodeIP == "" || snapshotID == "" {
		return nil
	}
	return cleanupPauseSnapshotOnCubelet(ctx, cubeletAddr(nodeIP), requestID, snapshotID, backend)
}

func destroyPausedTombstone(ctx context.Context, addr, requestID, sandboxID, hostIP string) error {
	destroyRsp, err := destroyOnCubelet(ctx, addr, &cubebox.DestroyCubeSandboxRequest{
		RequestID: requestID,
		SandboxID: sandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationPauseDeleteTombstone: "true",
			constants.CubeAnnotationsInsType:             cubebox.InstanceType_cubebox.String(),
		},
	})
	if err != nil {
		return fmt.Errorf("delete paused tombstone %s on %s: %w", sandboxID, hostIP, err)
	}
	return checkDestroyRet(destroyRsp, sandboxID, "delete paused tombstone")
}

func destroyFailedPauseSandbox(ctx context.Context, addr, requestID, sandboxID, hostIP string) error {
	destroyRsp, err := destroyOnCubelet(ctx, addr, &cubebox.DestroyCubeSandboxRequest{
		RequestID: requestID,
		SandboxID: sandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsInsType: cubebox.InstanceType_cubebox.String(),
		},
	})
	if err != nil {
		return fmt.Errorf("destroy failed-pause sandbox %s on %s: %w", sandboxID, hostIP, err)
	}
	if err := checkDestroyRet(destroyRsp, sandboxID, "destroy failed-pause sandbox"); err != nil {
		return err
	}
	if destroyRsp != nil {
		volrefcount.ApplyFromExtInfo(ctx, destroyRsp.GetExtInfo())
	}
	return nil
}

func checkDestroyRet(destroyRsp *cubebox.DestroyCubeSandboxResponse, sandboxID, what string) error {
	if destroyRsp == nil || destroyRsp.GetRet() == nil {
		return nil
	}
	code := destroyRsp.GetRet().GetRetCode()
	if code == cubeleterrorcode.ErrorCode_Success || code == cubeleterrorcode.ErrorCode_OK {
		return nil
	}
	msg := destroyRsp.GetRet().GetRetMsg()
	if strings.Contains(strings.ToLower(msg), "not found") {
		return nil
	}
	return fmt.Errorf("%s %s ret=%v msg=%s", what, sandboxID, code, msg)
}

func cleanupPauseSnapshotOnCubelet(ctx context.Context, addr, requestID, snapshotID, backend string) error {
	if normalized, ok, err := constants.OptionalSnapshotBackend(backend); err == nil && ok {
		backend = normalized
	} else {
		backend = ""
	}
	rsp, err := cleanupTemplateOnCubelet(ctx, addr, &cubebox.CleanupTemplateRequest{
		RequestID:  requestID,
		TemplateID: snapshotID,
		Backend:    backend,
	})
	if err != nil {
		return fmt.Errorf("cleanup pause snap %s: %w", snapshotID, err)
	}
	if rsp == nil || rsp.GetRet() == nil {
		return fmt.Errorf("nil CleanupTemplate response for pause snap %s", snapshotID)
	}
	code := rsp.GetRet().GetRetCode()
	if code != cubeleterrorcode.ErrorCode_Success && code != cubeleterrorcode.ErrorCode_OK {
		return fmt.Errorf("cleanup pause snap %s ret=%v msg=%s",
			snapshotID, code, rsp.GetRet().GetRetMsg())
	}
	return nil
}
