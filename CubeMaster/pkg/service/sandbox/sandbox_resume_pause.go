// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/retry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/remotestatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	// pauseCubeletRPCTimeout is the unified Pause budget (CubeAPI / SDK / Master
	//↔Cubelet). Cubelet finishes PauseToSnapshot + keep_tombstone Destroy in
	// one Update RPC and returns ext_info. On RPC timeout Master records FAILED;
	// Resume may heal only for timeout + Cubelet PAUSED. Explicit Cubelet
	// failure cannot Resume (delete only).
	pauseCubeletRPCTimeout = 120 * time.Second
)

var decidePauseResumePlacementFn = restoreplace.Decide

// pauseSandbox:
//  1. allocate snap-* and record CREATING binding
//  2. Cubelet Update(pause): PauseToSnapshot + in-process keep_tombstone Destroy
//  3. on success: ApplyFromExtInfo + mark pause binding READY
//
// Called under sandboxlock. Returns only after READY or FAILED is recorded so
// resume/delete cannot interleave. Never CleanupTemplate / delete the sandbox record.
func pauseSandbox(ctx context.Context, req *types.UpdateRequest, hostID, hostIP string) *types.Res {
	return pauseSandboxAttempt(ctx, req, hostID, hostIP, true, time.Now().Add(sandboxlock.PauseTTL))
}

func pauseSandboxAttempt(ctx context.Context, req *types.UpdateRequest, hostID, hostIP string, allowReroute bool, lockDeadline time.Time) *types.Res {
	rsp := &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	// Resume success + failed pausesnap.Delete must not brick the next Pause.
	newHostID, newHostIP, redirected, delErr := clearStalePauseBindingIfRunning(ctx, req.RequestID, req.SandboxID, hostIP)
	if delErr != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
		rsp.Ret.RetMsg = fmt.Sprintf("delete stale pause binding: %v", delErr)
		return rsp
	}
	if redirected {
		hostID, hostIP = newHostID, newHostIP
	}
	nodeID := strings.TrimSpace(hostID)
	if nodeID == "" {
		if n, ok := localcache.GetNodesByIp(hostIP); ok {
			nodeID = n.ID()
		}
	}

	// Client-supplied backend is ignored. Pause follows the sandbox spec
	// Master persisted at create (itself inherited from the template).
	req.Backend = ""
	var template string
	var fields webhook.LifecycleFields
	if spec, specErr := sandboxspec.Get(ctx, req.SandboxID); specErr == nil && spec != nil {
		req.Backend = spec.Backend
		if lifecyclePublisher.Enabled() {
			template, fields = webhook.PrepareLifecycle(spec)
		}
	}
	snapID, err := pausesnap.Begin(ctx, req.SandboxID, nodeID, hostIP, req.InstanceType, req.Backend)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = fmt.Sprintf("begin pause snapshot: %v", err)
		return rsp
	}

	calleeEndpoint := cubelet.GetCubeletAddr(hostIP)
	cubeletReq := &cubebox.UpdateCubeSandboxRequest{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction:     "pause",
			constants.CubeAnnotationsInsType:          req.InstanceType,
			constants.CubeAnnotationPauseSnapshotID:   snapID,
			constants.CubeAnnotationRuntimeSnapshotID: snapID,
		},
	}
	if b := strings.TrimSpace(req.Backend); b != "" {
		cubeletReq.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
	log.G(ctx).Infof("pause: sandbox=%s snap=%s host=%s", req.SandboxID, snapID, hostIP)
	pauseAttrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrSandboxID, req.SandboxID),
		attribute.String(telemetry.AttrSnapshotID, snapID),
	}
	if nodeID != "" {
		pauseAttrs = append(pauseAttrs, attribute.String(telemetry.AttrNodeID, nodeID))
	}
	if hostIP != "" {
		pauseAttrs = append(pauseAttrs, attribute.String(telemetry.AttrNodeIP, hostIP))
	}
	if b := strings.TrimSpace(req.Backend); b != "" {
		pauseAttrs = append(pauseAttrs, attribute.String(telemetry.AttrBackend, b))
	}
	if s := updateStagesFrom(ctx); s != nil {
		s.annotate(pauseAttrs...)
		ctx = s.enter(ctx, s.runtime, pauseAttrs...)
	}
	rpcTimeout := min(pauseCubeletRPCTimeout, time.Until(lockDeadline))
	if rpcTimeout <= 0 {
		pausesnap.Abort(ctx, req.SandboxID, snapID)
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		rsp.Ret.RetMsg = "pause lock budget exhausted before cubelet rpc"
		return rsp
	}
	cubeRsp, err := cubelet.UpdateWithTimeout(ctx, calleeEndpoint, cubeletReq, rpcTimeout)
	if err != nil || cubeRsp == nil || cubeRsp.GetRet() == nil {
		msg := "cubelet pause response is nil"
		if err != nil {
			msg = err.Error()
		}
		// Timeout / incomplete RPC: FAILED. Resume may heal if Cubelet PAUSED.
		// Explicit nil-ret without err is also FAILED (no Resume).
		if err != nil && isPauseRPCTimeout(err) {
			log.G(ctx).Warnf("pause rpc timed out sandbox=%s snap=%s: %v", req.SandboxID, snapID, err)
		}
		pausesnap.MarkFailed(ctx, req.SandboxID, snapID, msg)
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		rsp.Ret.RetMsg = msg
		return rsp
	}
	rsp.Ret.RetCode = int(cubeRsp.GetRet().GetRetCode())
	rsp.Ret.RetMsg = cubeRsp.GetRet().GetRetMsg()
	// Apply volume ref deltas whenever Cubelet returned a response with
	// ext_info — including explicit Pause failure after a successful Detach
	// (node 1→0). Timeout / nil-response paths have no ext_info (do not adjust).
	volrefcount.ApplyFromExtInfo(ctx, cubeRsp.GetExtInfo())
	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		if isPauseMissingSandboxErr(rsp) {
			// Cubelet returns 130483 only from initial cubeboxMgr.Get before pause
			// work starts; abort the CREATING binding so Resume is never wedged.
			pausesnap.Abort(ctx, req.SandboxID, snapID)
			if allowReroute {
				if newHostID, newHostIP, ok := findRunningRerouteHost(ctx, req.SandboxID, hostIP); ok {
					log.G(ctx).Infof("pause: sandbox=%s not found on %s; rerouting pause to %s",
						req.SandboxID, hostIP, newHostIP)
					if s := updateStagesFrom(ctx); s != nil {
						s.end(rsp.Ret.RetCode)
					}
					localcache.SetSandboxCache(req.SandboxID, &localcache.SandboxCache{
						SandboxID: req.SandboxID,
						HostID:    newHostID,
						HostIP:    newHostIP,
					})
					return pauseSandboxAttempt(ctx, req, newHostID, newHostIP, false, lockDeadline)
				}
			}
			return rsp
		}
		released := volrefcount.ReleasedVolumeIDs(cubeRsp.GetExtInfo())
		finalizePauseCubeletFailure(ctx, req.SandboxID, snapID, rsp.Ret.RetMsg, released)
		return rsp
	}

	var volumeIDs []string
	if raw := cubeRsp.GetExtInfo()[cubebox.ExtPausePluginVolumeIDs]; len(raw) == 0 || json.Unmarshal(raw, &volumeIDs) != nil {
		volumeIDs = volrefcount.ReleasedVolumeIDs(cubeRsp.GetExtInfo())
	}
	exportUUIDs := ""
	if constants.IsRemoteTrackedBackend(req.Backend) {
		exportUUIDs = strings.TrimSpace(cubeRsp.GetRemoteUuids())
		if exportUUIDs == "" {
			exportUUIDs = remoteUUIDsFromExtInfo(cubeRsp.GetExtInfo())
		}
		// Empty uuids means export failed or still pending on Cubelet.
		// Pause itself succeeded — same-node Resume does not need uuids;
		// Complete records remote_status=failed when uuids are empty.
	}
	// Cubelet has released the host ports and sandbox IP, so stop routing to
	// them now. Waiting for Complete would keep the route alive when the
	// metadata write fails, and that FAILED sandbox cannot be resumed anyway.
	releasePausedSandboxRoute(ctx, req.SandboxID, nodeID, hostIP)
	if s := updateStagesFrom(ctx); s != nil {
		ctx = s.enter(ctx, s.finalize, pauseAttrs...)
	}
	if err := pausesnap.Complete(ctx, req.SandboxID, snapID, nodeID, hostIP, req.InstanceType, volumeIDs, exportUUIDs); err != nil {
		pausesnap.MarkFailedWithVolumes(ctx, req.SandboxID, snapID, err.Error(), volumeIDs)
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		rsp.Ret.RetMsg = fmt.Sprintf("pause ok on cubelet but master meta failed: %v", err)
		return rsp
	}
	if pauseNeedsRemoteStatusWatch(req.Backend) {
		remotestatus.WatchPause(ctx, snapID, nodeID, hostIP, req.Backend)
	}
	runAfterUpdateSandboxSuccessHook(ctx, req.SandboxID, req.InstanceType, "pause", req.RequestID)
	if lifecyclePublisher.Enabled() {
		fields.PauseMode = "full"
		lifecyclePublisher.Publish(webhook.TypePaused, req.SandboxID, template, fields)
	}
	return rsp
}

// pauseNeedsRemoteStatusWatch is independent of remote_uuids: JFS publishes
// through its shared namespace and therefore has no UUIDs, but still needs its
// JuiceFS writeback readiness tracked.
func pauseNeedsRemoteStatusWatch(backend string) bool {
	return constants.IsRemoteTrackedBackend(backend)
}

// isPauseBusyReject reports a Cubelet/Shim preflight reject: open exec
// sessions forbid Pause while the MicroVM is still running. Matching the
// Shim wording keeps Master aligned with Cubelet without a new wire code.
func isPauseBusyReject(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "pause forbidding") ||
		strings.Contains(lower, "terminate exec tasks first")
}

// finalizePauseCubeletFailure records a definitive Cubelet Pause failure.
// Busy rejects are retryable (VM still running): drop the CREATING binding so
// CLM/auto-pause can try again. Any other failure stays terminal FAILED.
func finalizePauseCubeletFailure(ctx context.Context, sandboxID, snapID, msg string, released ...[]string) {
	if isPauseBusyReject(msg) {
		log.G(ctx).Infof("pause busy reject; aborting binding sandbox=%s snap=%s: %s",
			sandboxID, snapID, strings.TrimSpace(msg))
		pausesnap.Abort(ctx, sandboxID, snapID)
		return
	}
	// Definitive Cubelet failure: cannot Resume (delete only). Record volumes
	// whose 1→0 was already applied.
	var volumeIDs []string
	if len(released) > 0 {
		volumeIDs = released[0]
	}
	if len(volumeIDs) > 0 {
		pausesnap.MarkFailedWithVolumes(ctx, sandboxID, snapID, msg, volumeIDs)
		return
	}
	pausesnap.MarkFailed(ctx, sandboxID, snapID, msg)
}

func cubeletReportsRunning(ctx context.Context, hostIP, sandboxID string) bool {
	return cubeletReportsStateWithTimeout(ctx, hostIP, sandboxID, cubebox.ContainerState_CONTAINER_RUNNING, 0)
}

func cubeletReportsRunningWithTimeout(ctx context.Context, hostIP, sandboxID string, timeout time.Duration) bool {
	return cubeletReportsStateWithTimeout(ctx, hostIP, sandboxID, cubebox.ContainerState_CONTAINER_RUNNING, timeout)
}

func cubeletReportsState(ctx context.Context, hostIP, sandboxID string, want cubebox.ContainerState) bool {
	return cubeletReportsStateWithTimeout(ctx, hostIP, sandboxID, want, 0)
}

func cubeletReportsStateWithTimeout(ctx context.Context, hostIP, sandboxID string, want cubebox.ContainerState, timeout time.Duration) bool {
	if strings.TrimSpace(hostIP) == "" {
		return false
	}
	container, err := probeCubeletSandboxWithTimeout(ctx, hostIP, sandboxID, timeout)
	if err != nil {
		log.G(ctx).Warnf("pause: probe sandbox=%s state=%s on %s: %v", sandboxID, want, hostIP, err)
		return false
	}
	return container != nil && container.GetState() == want
}

func probeCubeletSandbox(ctx context.Context, hostIP, sandboxID string) (*cubebox.Container, error) {
	return probeCubeletSandboxWithTimeout(ctx, hostIP, sandboxID, 0)
}

func probeCubeletSandboxWithTimeout(ctx context.Context, hostIP, sandboxID string, timeout time.Duration) (*cubebox.Container, error) {
	addr := cubelet.GetCubeletAddr(hostIP)
	req := &cubebox.ListCubeSandboxRequest{Id: &sandboxID}
	var (
		listRsp *cubebox.ListCubeSandboxResponse
		err     error
	)
	if timeout > 0 {
		listRsp, err = cubelet.ListWithTimeout(ctx, addr, req, timeout)
	} else {
		listRsp, err = cubelet.List(ctx, addr, req)
	}
	if err != nil {
		return nil, err
	}
	if listRsp == nil {
		return nil, errors.New("empty Cubelet response")
	}
	if len(listRsp.GetItems()) == 0 {
		return nil, nil
	}
	for _, item := range listRsp.GetItems() {
		if item.GetId() != sandboxID {
			continue
		}
		for _, container := range item.GetContainers() {
			if container.GetId() == sandboxID {
				return container, nil
			}
		}
	}
	return nil, errors.New("Cubelet response has no matching sandbox container")
}

var (
	errPauseSnapshotFailed  = errors.New("cannot resume: pause snapshot status=FAILED")
	errPauseResumeNoHost    = errors.New("cannot resume: pause rpc timed out (no host to probe)")
	errPauseResumeGone      = errors.New("cannot resume: pause rpc timed out and sandbox has exited or is missing")
	errResumeAlreadyRunning = errors.New("sandbox is already running")
)

const resumeUnrecoverable = "resume_unrecoverable"

// rewriteSandboxProxyMapFn rewrites a resumed route and invalidates peers.
var rewriteSandboxProxyMapFn = func(ctx context.Context, proxy *proxytypes.SandboxProxyMap) error {
	err := publishSandboxProxyMap(ctx, proxy)
	// A failed write may still have applied.
	localcache.PublishSandboxRouteInvalidate(ctx, proxy.SandboxID)
	return err
}

func recoverTimedOutPauseForResume(ctx context.Context, req *types.UpdateRequest, rec *pausesnap.Record, hostIP string) (*pausesnap.Record, error) {
	if !isPauseTimeoutFailure(rec) {
		if e := strings.TrimSpace(rec.LastError); e != "" {
			return nil, fmt.Errorf("%w (%s)", errPauseSnapshotFailed, e)
		}
		return nil, errPauseSnapshotFailed
	}
	nodeID := strings.TrimSpace(rec.NodeID)
	probeIP := strings.TrimSpace(hostIP)
	if ip := strings.TrimSpace(rec.NodeIP); ip != "" {
		probeIP = ip
	}
	currentHost := false
	if nodeID != "" {
		if node, ok := localcache.GetNode(nodeID); ok && node.HostIP() != "" {
			probeIP, currentHost = node.HostIP(), node.Healthy
		}
	}
	if probeIP == "" {
		if nodeID != "" {
			return nil, errors.New("cannot resume: pause source node has no registered address yet")
		}
		return nil, errPauseResumeNoHost
	}
	container, err := probeCubeletSandbox(ctx, probeIP, req.SandboxID)
	if err != nil {
		return nil, fmt.Errorf("cannot resume: probe after pause rpc timeout: %w", err)
	}
	if container == nil {
		if currentHost {
			return nil, errPauseResumeGone
		}
		return nil, errors.New("cannot resume: sandbox not found at the last known pause address")
	}
	switch container.GetState() {
	case cubebox.ContainerState_CONTAINER_RUNNING:
		if err := pausesnap.Delete(ctx, rec.SnapshotID); err != nil {
			return nil, fmt.Errorf("cannot resume: clear timed-out pause binding: %w", err)
		}
		return nil, errResumeAlreadyRunning
	case cubebox.ContainerState_CONTAINER_PAUSED:
	case cubebox.ContainerState_CONTAINER_EXITED:
		switch container.GetRestartStats().GetRestartState() {
		case "", "Succeeded", "Failed", "GaveUp":
			if currentHost {
				return nil, errPauseResumeGone
			}
		}
		fallthrough
	default:
		return nil, fmt.Errorf("cannot resume: pause rpc timed out and cubelet reports %s", container.GetState())
	}
	if nodeID == "" {
		if n, ok := localcache.GetNodesByIp(probeIP); ok {
			nodeID = n.ID()
		}
	}
	log.G(ctx).Warnf("resume: healing timed-out pause binding sandbox=%s snap=%s host=%s (cubelet PAUSED; no ext_info)",
		req.SandboxID, rec.SnapshotID, probeIP)
	// No ApplyFromExtInfo: timeout means Master never saw volume events.
	if err := pausesnap.Complete(ctx, req.SandboxID, rec.SnapshotID, nodeID, probeIP, req.InstanceType, nil, rec.ExportUUIDs); err != nil {
		return nil, fmt.Errorf("cannot resume: pause timeout heal complete failed: %w", err)
	}
	healed, err := pausesnap.GetBySandbox(ctx, req.SandboxID)
	if err != nil || healed == nil {
		return nil, fmt.Errorf("cannot resume: pause heal lost binding: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(healed.Status), "READY") {
		return nil, fmt.Errorf("cannot resume: pause heal left status=%s", healed.Status)
	}
	return healed, nil
}

func isPauseRPCTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.DeadlineExceeded {
		return true
	}
	return isPauseTimeoutMessage(err.Error())
}

func isPauseTimeoutFailure(rec *pausesnap.Record) bool {
	if rec == nil {
		return false
	}
	return isPauseTimeoutMessage(rec.LastError)
}

func isPauseTimeoutMessage(msg string) bool {
	e := strings.ToLower(strings.TrimSpace(msg))
	if e == "" {
		return false
	}
	return strings.Contains(e, "deadline exceeded") ||
		strings.Contains(e, "context deadline") ||
		strings.Contains(e, "client.timeout") ||
		(strings.Contains(e, "timeout") && strings.Contains(e, "rpc"))
}

// isPauseMissingSandboxErr reports the Cubelet 130483 "key not found" error
// returned when Cubelet's initial cubeboxMgr.Get lookup
// (Cubelet/services/cubebox/update.go -> utils.ErrorKeyNotFound) fails after a
// cross-node resume dropped the local record. Note that Cubelet also emits
// 130483 (ErrorCode_InvalidParamFormat) for parameter/layout validation in
// update.go and pause_cow.go, so both the code and the "key not found" marker
// are matched intentionally.
func isPauseMissingSandboxErr(rsp *types.Res) bool {
	if rsp == nil || rsp.Ret == nil {
		return false
	}
	return rsp.Ret.RetCode == int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_InvalidParamFormat)) &&
		strings.Contains(strings.ToLower(rsp.Ret.RetMsg), "key not found")
}

// findRunningRerouteHost checks the shared Redis proxy map for a node other
// than currentHostIP where the sandbox is actively RUNNING, bounding the probe
// with stalePauseProbeTimeout so an unresponsive node cannot exhaust PauseTTL.
func findRunningRerouteHost(ctx context.Context, sandboxID, currentHostIP string) (string, string, bool) {
	pm, ok := getSandboxProxyMapFn(ctx, sandboxID)
	if !ok || pm == nil {
		return "", "", false
	}
	targetIP := strings.TrimSpace(pm.HostIP)
	if targetIP == "" || targetIP == strings.TrimSpace(currentHostIP) {
		return "", "", false
	}
	probeCtx, cancel := context.WithTimeout(ctx, stalePauseProbeTimeout)
	defer cancel()
	if !cubeletReportsRunningWithTimeout(probeCtx, targetIP, sandboxID, stalePauseProbeTimeout) {
		return "", "", false
	}
	return strings.TrimSpace(pm.HostID), targetIP, true
}

const (
	stalePauseProbeTimeout     = 5 * time.Second
	maxStalePauseProbeDuration = 3 * stalePauseProbeTimeout
)

// clearStalePauseBindingIfRunning drops a leftover pause binding when the
// sandbox is already RUNNING (typical: Resume succeeded but pausesnap.Delete
// failed, or a previous pause failed on a stale pre-restore node). Probes the
// shared proxy map host, caller's resolved hostIP, and rec.NodeIP with a
// bounded per-probe timeout so a stale host cannot stall the pause lock or
// hide a live sandbox, returning the discovered live host when it differs from
// hostIP so the caller can dispatch directly there without hitting an
// unreachable stale node.
func clearStalePauseBindingIfRunning(ctx context.Context, requestID, sandboxID, hostIP string) (string, string, bool, error) {
	rec, err := pausesnap.GetBySandbox(ctx, sandboxID)
	if err != nil || rec == nil || strings.TrimSpace(rec.SnapshotID) == "" {
		return "", "", false, nil
	}
	type probeCandidate struct {
		hostID string
		hostIP string
	}
	candidates := make([]probeCandidate, 0, 3)
	addCandidate := func(id, ip string) {
		ip = strings.TrimSpace(ip)
		id = strings.TrimSpace(id)
		if ip == "" {
			return
		}
		for i := range candidates {
			if candidates[i].hostIP == ip {
				if candidates[i].hostID == "" {
					candidates[i].hostID = id
				}
				return
			}
		}
		candidates = append(candidates, probeCandidate{hostID: id, hostIP: ip})
	}
	if pm, ok := getSandboxProxyMapFn(ctx, sandboxID); ok && pm != nil {
		// Shared proxy map is authoritative across replicas; probe it first.
		addCandidate(pm.HostID, pm.HostIP)
	}
	trimmedHostIP := strings.TrimSpace(hostIP)
	addCandidate("", trimmedHostIP)
	addCandidate(rec.NodeID, rec.NodeIP)
	if len(candidates) == 0 {
		return "", "", false, nil
	}
	running := false
	var redirectedHostID, redirectedHostIP string
	var redirected bool
	loopCtx, loopCancel := context.WithTimeout(ctx, maxStalePauseProbeDuration)
	defer loopCancel()
	for _, c := range candidates {
		probeCtx, cancel := context.WithTimeout(loopCtx, stalePauseProbeTimeout)
		ok := cubeletReportsRunningWithTimeout(probeCtx, c.hostIP, sandboxID, stalePauseProbeTimeout)
		cancel()
		if !ok {
			continue
		}
		running = true
		if c.hostIP != trimmedHostIP {
			targetHostID := c.hostID
			if targetHostID == "" {
				if n, found := localcache.GetNodesByIp(c.hostIP); found {
					targetHostID = n.ID()
				}
			}
			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
				SandboxID: sandboxID,
				HostID:    targetHostID,
				HostIP:    c.hostIP,
			})
			redirectedHostID, redirectedHostIP, redirected = targetHostID, c.hostIP, true
		}
		break
	}
	if !running {
		return "", "", false, nil
	}
	log.G(ctx).Warnf("pause: clearing stale pause binding sandbox=%s snap=%s (sandbox is RUNNING)",
		sandboxID, rec.SnapshotID)
	if delErr := pausesnap.Delete(ctx, rec.SnapshotID); delErr != nil {
		log.G(ctx).Warnf("pause: delete stale binding %s: %v", rec.SnapshotID, delErr)
		return "", "", false, delErr
	}
	return redirectedHostID, redirectedHostIP, redirected, nil
}

// runningHostForLostResume returns the node on which a sandbox whose pause
// binding is gone is RUNNING, or "" if none of the candidates report it.
//
// hostIP comes from this replica's process-local cache first, which on a
// multi-replica CubeMaster can still name the pre-pause node after another
// replica resumed the sandbox on a different node. The winning resume always
// rewrites the shared Redis proxy map, so that host is probed as well. When
// the sandbox is found elsewhere, the local cache is corrected so the next
// lifecycle call on this replica goes to the right node.
func runningHostForLostResume(ctx context.Context, sandboxID, hostIP string) string {
	hostIP = strings.TrimSpace(hostIP)
	candidates := []string{hostIP}
	proxyHost, pmHostID := "", ""
	if pm, ok := getSandboxProxyMapFn(ctx, sandboxID); ok && pm != nil {
		proxyHost = strings.TrimSpace(pm.HostIP)
		if proxyHost != "" && proxyHost != hostIP {
			candidates = append(candidates, proxyHost)
			pmHostID = pm.HostID
		}
	}
	for _, ip := range candidates {
		if !cubeletReportsRunning(ctx, ip, sandboxID) {
			continue
		}
		if ip != hostIP {
			log.G(ctx).Infof("resume: sandbox=%s already running on %s (local cache had %q)",
				sandboxID, ip, hostIP)
			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
				SandboxID: sandboxID,
				HostID:    pmHostID,
				HostIP:    ip,
			})
		}
		return ip
	}
	return ""
}

// existingCrossNodeResumeTarget returns the peer a previous resume created the
// sandbox on. hostIP comes from the request's route resolution, which already
// follows the shared proxy map written before that attempt's commit.
func existingCrossNodeResumeTarget(
	ctx context.Context,
	rec *pausesnap.Record,
	createReq *types.CreateCubeSandboxReq,
	hostIP string,
) (nodeID, nodeIP string, ok bool, err error) {
	if rec == nil || createRequestHasHostMount(createReq) ||
		!restoreplace.CanCrossNode(rec.Backend, rec.RemoteStatus) {
		return "", "", false, nil
	}
	nodeIP = strings.TrimSpace(hostIP)
	if nodeIP == "" || nodeIP == strings.TrimSpace(rec.NodeIP) {
		return "", "", false, nil
	}
	if !cubeletReportsRunning(ctx, nodeIP, rec.SandboxID) {
		return "", "", false, nil
	}
	if n, found := localcache.GetNodesByIp(nodeIP); found && n != nil {
		nodeID = n.ID()
	}
	if nodeID == "" {
		return "", "", false, fmt.Errorf("resume: sandbox %s already runs on %s but its node id is unknown",
			rec.SandboxID, nodeIP)
	}
	return nodeID, nodeIP, true, nil
}

// resumeFromPauseSnapshot asks Cubelet to Create with only sandboxID + snapID;
// Cubelet expands sandbox_spec.json (incl. volume mounts) and Attaches volumes.
func resumeFromPauseSnapshot(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
	rsp := &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	rec, err := pausesnap.GetBySandbox(ctx, req.SandboxID)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		if errors.Is(err, pausesnap.ErrNotFound) {
			// A resume that lost the race to another resume (e.g. SDK connect
			// vs CLM auto-resume) reaches here after the winner already
			// dropped the binding. Report "already running" so callers can
			// treat it as a no-op instead of a hard failure.
			if runningHostForLostResume(ctx, req.SandboxID, hostIP) != "" {
				rsp.Ret.RetCode = int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid))
				rsp.Ret.RetMsg = fmt.Sprintf("sandbox %s is already running", req.SandboxID)
				return rsp
			}
			rsp.Ret.RetMsg = fmt.Sprintf("no pause snapshot for sandbox %s", req.SandboxID)
			rsp.Ret.RetReason = resumeUnrecoverable
		} else {
			rsp.Ret.RetMsg = fmt.Sprintf("load pause snapshot: %v", err)
		}
		return rsp
	}
	if !strings.EqualFold(strings.TrimSpace(rec.Status), "READY") {
		if strings.EqualFold(strings.TrimSpace(rec.Status), pausesnap.StatusFailed) {
			healed, healErr := recoverTimedOutPauseForResume(ctx, req, rec, hostIP)
			if healErr != nil {
				rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
				rsp.Ret.RetMsg = healErr.Error()
				switch {
				case errors.Is(healErr, errResumeAlreadyRunning):
					rsp.Ret.RetCode = int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid))
					rsp.Ret.RetMsg = fmt.Sprintf("sandbox %s is already running", req.SandboxID)
				case errors.Is(healErr, errPauseSnapshotFailed), errors.Is(healErr, errPauseResumeNoHost), errors.Is(healErr, errPauseResumeGone):
					rsp.Ret.RetReason = resumeUnrecoverable
				}
				return rsp
			}
			rec = healed
		} else {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			msg := fmt.Sprintf("cannot resume: pause snapshot status=%s", rec.Status)
			if e := strings.TrimSpace(rec.LastError); e != "" {
				msg = fmt.Sprintf("%s (%s)", msg, e)
			}
			rsp.Ret.RetMsg = msg
			return rsp
		}
	}
	snapID := rec.SnapshotID

	createReq := loadResumeSandboxSpec(ctx, req.SandboxID)
	// A previous attempt may have resumed the sandbox on a peer and only
	// failed to commit; the shared proxy map names that peer.
	if nodeID, nodeIP, ok, perr := existingCrossNodeResumeTarget(ctx, rec, createReq, hostIP); perr != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_SelectNodesFailed)
		rsp.Ret.RetMsg = perr.Error()
		return rsp
	} else if ok {
		restartPolicy := ""
		if createReq != nil {
			restartPolicy = createReq.RestartPolicy
		}
		if commitErr := commitSandboxMove(ctx, req.SandboxID, nodeID, nodeIP, restartPolicy, "", nil, nil, nil); commitErr != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = fmt.Sprintf("resume moved sandbox to %s but durable move failed: %v", nodeIP, commitErr)
			return rsp
		}
		localcache.SetSandboxCache(req.SandboxID, &localcache.SandboxCache{
			SandboxID: req.SandboxID,
			HostID:    nodeID,
			HostIP:    nodeIP,
		})
		log.G(ctx).Infof("resume-from-pause: sandbox=%s already runs on %s; committing the recorded move",
			req.SandboxID, nodeIP)
		rsp.Ret.RetCode = int(errorcode.ErrorCode_Success)
		rsp.Ret.RetMsg = errorcode.ErrorCode_Success.String()
		return finishResume(ctx, rsp, req, rec, createReq, snapID, nodeIP)
	}
	volumeIDs, err := resumePluginVolumeIDs(rec.PluginVolumeIDs, createReq)
	if err != nil {
		rsp.Ret.RetReason = resumeUnrecoverable
	} else {
		err = validatePauseResumeVolumes(volumeIDs)
		if errors.Is(err, errVolumeNotFound) {
			rsp.Ret.RetReason = resumeUnrecoverable
		}
	}
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		return rsp
	}

	instanceType := strings.TrimSpace(req.InstanceType)
	if instanceType == "" {
		instanceType = rec.InstanceType
	}
	if instanceType == "" {
		instanceType = cubebox.InstanceType_cubebox.String()
	}

	placement, err := resumePlacement(ctx, rec, instanceType, createReq)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_SelectNodesFailed)
		rsp.Ret.RetMsg = err.Error()
		return rsp
	}
	targetIP := strings.TrimSpace(hostIP)
	targetNodeID := strings.TrimSpace(rec.NodeID)
	if rec.NodeIP != "" {
		targetIP = rec.NodeIP
	}
	if placement != nil {
		if id := strings.TrimSpace(placement.NodeID); id != "" {
			targetNodeID = id
		}
		if ip := strings.TrimSpace(placement.NodeIP); ip != "" {
			targetIP = ip
		}
	}
	targetIP = localcache.ResolveNodeIP(targetNodeID, targetIP)
	if targetIP == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_SelectNodesFailed)
		rsp.Ret.RetMsg = "resume placement returned no host IP"
		return rsp
	}

	crossNode := placement != nil && placement.CrossNode

	// Thin Create: identity + snapshot binding. Containers/volumes come from
	// Cubelet sandbox_spec.json. Recreate-needed network fields are also
	// injected from Master sandboxspec (same store snapshot/template commit
	// uses) so legacy pause packages without cube_network_config still
	// rebuild egress policy; Cubelet prefers packed values when present.
	cubeletReq := &cubebox.RunCubeSandboxRequest{
		RequestID:    req.RequestID,
		InstanceType: instanceType,
		Annotations: map[string]string{
			constants.CubeAnnotationDesiredSandboxID:          req.SandboxID,
			constants.CubeAnnotationRuntimeSnapshotID:         snapID,
			constants.CubeAnnotationRuntimeSnapshotAttachedAt: time.Now().UTC().Format(time.RFC3339Nano),
			constants.CubeAnnotationPauseSnapshotID:           snapID,
		},
	}
	if b := strings.TrimSpace(rec.Backend); b != "" {
		cubeletReq.Backend = b
		cubeletReq.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
	if constants.IsS3Backend(rec.Backend) {
		if raw := strings.TrimSpace(rec.ExportUUIDs); raw != "" {
			cubeletReq.Annotations[constants.CubeAnnotationSnapshotRemoteUUIDs] = raw
		}
	}
	if crossNode {
		// Only Master knows the target holds no replica. Saying so lets
		// Cubelet import the package up front instead of inferring it from a
		// catalog miss, and lets it reject a restore it cannot serve.
		if constants.IsS3Backend(rec.Backend) {
			cubeletReq.Annotations[constants.CubeAnnotationSnapshotCrossNode] = "true"
		}
	}
	fillResumeRecreateFields(ctx, req.SandboxID, cubeletReq, createReq)

	calleeEndpoint := cubelet.GetCubeletAddr(targetIP)
	if crossNode {
		log.G(ctx).Infof("resume-from-pause: cross-node sandbox=%s snap=%s origin=%s target=%s",
			req.SandboxID, snapID, rec.NodeIP, targetIP)
	} else {
		log.G(ctx).Infof("resume-from-pause: sandbox=%s snap=%s host=%s", req.SandboxID, snapID, targetIP)
	}
	resumeAttrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrSandboxID, req.SandboxID),
		attribute.String(telemetry.AttrSnapshotID, snapID),
		attribute.Bool(telemetry.AttrCrossNode, crossNode),
	}
	if targetIP != "" {
		resumeAttrs = append(resumeAttrs, attribute.String(telemetry.AttrNodeIP, targetIP))
	}
	if b := strings.TrimSpace(rec.Backend); b != "" {
		resumeAttrs = append(resumeAttrs, attribute.String(telemetry.AttrBackend, b))
	}
	if s := updateStagesFrom(ctx); s != nil {
		s.annotate(resumeAttrs...)
		ctx = s.enter(ctx, s.runtime, resumeAttrs...)
	}
	result, err := createWithVolumeAdmission(ctx, calleeEndpoint, cubeletReq, volumeIDs)
	cubeRsp, guarded := result.rsp, result.guarded
	if guarded && result.createdSandboxID != "" && (err != nil || volumeCreateReportFailed(cubeRsp)) {
		originIP := strings.TrimSpace(rec.NodeIP)
		if cleanupFailedPauseResume(ctx, calleeEndpoint, cubeletReq, result.createdSandboxID) && originIP != "" && targetIP != originIP {
			// Only the origin needs a tombstone for the retained pause binding.
			if cleanupErr := pausesnap.DropPausedTombstone(ctx, req.RequestID, result.createdSandboxID, targetIP); cleanupErr != nil {
				log.G(ctx).Warnf("pause resume failover: drop target tombstone sandbox=%s target=%s: %v", result.createdSandboxID, targetIP, cleanupErr)
			}
		}
	}
	if err != nil || cubeRsp == nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		if err != nil {
			rsp.Ret.RetMsg = err.Error()
			if status, ok := ret.FromError(err); guarded && ok {
				rsp.Ret.RetCode = int(status.Code())
			}
		} else {
			rsp.Ret.RetMsg = "cubelet create response is nil"
		}
		return rsp
	}
	if cubeRsp.GetRet() == nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_Unknown)
		rsp.Ret.RetMsg = "cubelet create response ret is nil"
		return rsp
	}
	rsp.Ret.RetCode = int(cubeRsp.GetRet().GetRetCode())
	rsp.Ret.RetMsg = cubeRsp.GetRet().GetRetMsg()
	replay := false
	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		// The earlier attempt may have resumed on this target and only failed to
		// commit; record the move instead of creating again.
		replay = crossNode && targetNodeID != "" &&
			int(cubeRsp.GetRet().GetRetCode()) == int(cubeleterrorcode.ErrorCode_PreConditionFailed) &&
			sandboxOnTarget(ctx, targetIP, req.SandboxID)
		if !replay {
			return rsp
		}
		log.G(ctx).Infof("resume-from-pause: sandbox=%s already runs on %s; committing the recorded move",
			req.SandboxID, targetIP)
	}
	// A replay skips the create-only side effects below; the first attempt
	// applied them before its commit failed.
	if !replay {
		if got := strings.TrimSpace(cubeRsp.GetSandboxID()); got != "" && got != req.SandboxID {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_Unknown)
			rsp.Ret.RetMsg = fmt.Sprintf("pause resume returned different sandboxID %q (want %q)", got, req.SandboxID)
			return rsp
		}
	}
	if s := updateStagesFrom(ctx); s != nil {
		ctx = s.enter(ctx, s.finalize, resumeAttrs...)
	}
	if !replay {
		// Same as normal Create: apply node 0→1 (and only those) to Master.
		if !guarded {
			volrefcount.ApplyFromExtInfo(ctx, cubeRsp.GetExtInfo())
		}

		// Resume recreates the guest NIC / host ports. Normal Create writes Redis
		// proxy metadata in dealSuccResult; thin resume Create must rewrite it or
		// CubeProxy keeps routing to the pre-pause SandboxIP (same-node 504).
		if err := refreshProxyMapAfterResume(ctx, req.SandboxID, targetNodeID, targetIP, cubeRsp); err != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = fmt.Sprintf("refreshSandboxProxyMap after resume fail:%s", err.Error())
			return rsp
		}
	}
	// Cross-node resume moves the sandbox; update both durable placement rows.
	resumeNodeID := targetNodeID
	if placement != nil && strings.TrimSpace(placement.NodeID) != "" {
		resumeNodeID = strings.TrimSpace(placement.NodeID)
	}
	if crossNode {
		restartPolicy := ""
		if createReq != nil {
			restartPolicy = createReq.RestartPolicy
		}
		if err := commitSandboxMove(ctx, req.SandboxID, resumeNodeID, targetIP, restartPolicy, "", nil, nil, nil); err != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = fmt.Sprintf("resume moved sandbox to %s but durable move failed: %v", targetIP, err)
			return rsp
		}
		if replay {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_Success)
			rsp.Ret.RetMsg = errorcode.ErrorCode_Success.String()
		}
	}
	return finishResume(ctx, rsp, req, rec, createReq, snapID, targetIP)
}

// finishResume performs the post-commit resume cleanup and success hooks.
func finishResume(
	ctx context.Context,
	rsp *types.Res,
	req *types.UpdateRequest,
	rec *pausesnap.Record,
	createReq *types.CreateCubeSandboxReq,
	snapID, targetIP string,
) *types.Res {
	var proxyErr error
	if err := cubeproxy.InvalidateBackendCache(ctx, req.SandboxID, targetIP); err != nil {
		log.G(ctx).Warnf("resume %s: invalidate proxy cache: %v", req.SandboxID, err)
		proxyErr = err
	}

	// After Create the sandbox has a private rootfs, while reflink memory
	// restore may still use the pause package. The origin's PAUSED tombstone
	// goes synchronously: a quick Pause and Resume back onto origin would
	// otherwise meet it. Package cleanup runs in the background; Cubelet
	// no-ops while a live sandbox still restores from that catalog and GCs it
	// on the next Pause or Destroy.
	origin, packageNode := pausePackageNodes(rec.NodeIP, targetIP, rec.Backend)
	if origin != "" {
		if err := pausesnap.DropPausedTombstone(ctx, req.RequestID, req.SandboxID, origin); err != nil {
			log.G(ctx).Errorf("resume: sandbox %s runs on %s but origin %s still holds its PAUSED tombstone: %v",
				req.SandboxID, targetIP, origin, err)
		}
	}
	cleanupPausePackageAfterResume(ctx, req.RequestID, req.SandboxID, packageNode, rec.SnapshotID, rec.Backend)

	// Binding must go so the next Pause can allocate a new id.
	if err := pausesnap.Delete(ctx, snapID); err != nil {
		log.G(ctx).Warnf("resume: delete pause snap meta %s: %v", snapID, err)
	}
	runAfterUpdateSandboxSuccessHook(ctx, req.SandboxID, req.InstanceType, "resume", req.RequestID)

	if proxyErr != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterInternalError)
		rsp.Ret.RetMsg = fmt.Sprintf(
			"sandbox %s resumed on %s but CubeProxy kept its pre-pause route and will not reach it: %v",
			req.SandboxID, targetIP, proxyErr)
		log.G(ctx).Errorf("resume: %s", rsp.Ret.RetMsg)
	} else if lifecyclePublisher.Enabled() {
		template, fields := webhook.PrepareLifecycle(createReq)
		fields.ResumeMode = "restore"
		lifecyclePublisher.Publish(webhook.TypeResumed, req.SandboxID, template, fields)
	}
	return rsp
}

func cleanupFailedPauseResume(ctx context.Context, endpoint string, create *cubebox.RunCubeSandboxRequest, sandboxID string) bool {
	// Keep the snapshot and binding so the user can still Resume. Run on the
	// original target before releasing the Resume lock, not via the async
	// user-Delete worker, which can delete the snapshot on the origin.
	rsp, err := cubelet.Destroy(context.WithoutCancel(ctx), endpoint, &cubebox.DestroyCubeSandboxRequest{
		RequestID:   create.GetRequestID(),
		SandboxID:   sandboxID,
		Filter:      &cubebox.CubeSandboxFilter{InstanceType: create.GetInstanceType()},
		Annotations: map[string]string{constants.CubeAnnotationPauseKeepTombstone: "true"},
	})
	if err != nil || rsp.GetRet() == nil {
		log.G(ctx).Errorf("pause resume failover destroy outcome unknown sandbox=%s endpoint=%s: %v", sandboxID, endpoint, err)
		return false
	} else if code := rsp.GetRet().GetRetCode(); code != cubeleterrorcode.ErrorCode_Success && code != cubeleterrorcode.ErrorCode_OK {
		log.G(ctx).Errorf("pause resume failover destroy failed sandbox=%s endpoint=%s code=%v", sandboxID, endpoint, code)
		return false
	}
	// Create's +1 may not have been applied. Do not apply Destroy's deltas
	// separately or release the outstanding reservation from this reply.
	return true
}

// pausePackageNodes returns the origin to drop a PAUSED tombstone on (empty
// for same-node) and the node that should evaluate pause-package cleanup.
// Cross-node JFS cleanup goes to the target so its live-sandbox keep gate
// retains the shared package until the next Pause or Destroy.
func pausePackageNodes(recordNodeIP, targetIP, backend string) (origin, packageNode string) {
	origin = strings.TrimSpace(recordNodeIP)
	if origin == "" || origin == targetIP {
		return "", targetIP
	}
	if constants.IsJFSBackend(backend) {
		return origin, targetIP
	}
	return origin, origin
}

const resumePackageCleanupTimeout = 2 * time.Minute

// cleanupPausePackageAfterResume drops the pause package without holding up
// the Resume response. A failed or interrupted cleanup leaves the package to
// Cubelet's next-Pause / Destroy GC, as a failed synchronous one did.
var cleanupPausePackageAfterResume = func(ctx context.Context, requestID, sandboxID, nodeIP, snapshotID, backend string) {
	ctx = context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, resumePackageCleanupTimeout)
		defer cancel()
		if err := pausesnap.CleanupPauseSnapshot(ctx, requestID, nodeIP, snapshotID, backend); err != nil {
			log.G(ctx).Errorf("resume: sandbox %s is running but pause package %s on %s was not deleted: %v",
				sandboxID, snapshotID, nodeIP, err)
		}
	}()
}

// loadResumeSandboxSpec is the single sandboxspec.Get on the Resume path.
// Placement (host-mount pin) and thin-Create network fallback share the result.
func loadResumeSandboxSpec(ctx context.Context, sandboxID string) *types.CreateCubeSandboxReq {
	createReq, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil {
		if !errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) && !errors.Is(err, sandboxspec.ErrSandboxSpecStoreNotReady) {
			log.G(ctx).Warnf("resume: load sandboxspec for %s: %v", sandboxID, err)
		}
		return nil
	}
	return createReq
}

func fillResumeRecreateFields(ctx context.Context, sandboxID string, out *cubebox.RunCubeSandboxRequest, createReq *types.CreateCubeSandboxReq) {
	if out == nil || createReq == nil {
		return
	}
	out.CubeNetworkConfig = mapCubeNetworkConfig(createReq.CubeNetworkConfig)
	if nt := strings.TrimSpace(createReq.NetworkType); nt != "" {
		out.NetworkType = nt
	}
	if rh := strings.TrimSpace(createReq.RuntimeHandler); rh != "" {
		out.RuntimeHandler = rh
	}
	if err := getExposedPorts(createReq, out); err != nil {
		// Non-fatal: Cubelet may still recover ports from packed annotations.
		log.G(ctx).Warnf("resume: restore exposed_ports from sandboxspec for %s: %v", sandboxID, err)
	}
	if err := applyRestartPolicy(createReq, out); err != nil {
		log.G(ctx).Warnf("resume: restore restart policy for %s: %v", sandboxID, err)
	}
}

// refreshProxyMapAfterResume rewrites sandbox→backend routing, keeping policy
// fields from the pre-pause entry and leaving the old route on write failure.
func refreshProxyMapAfterResume(ctx context.Context, sandboxID, hostID, hostIP string, cubeRsp *cubebox.RunCubeSandboxResponse) error {
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	hostIP = strings.TrimSpace(hostIP)
	if sandboxID == "" || hostIP == "" || cubeRsp == nil {
		return fmt.Errorf("missing sandboxID/hostIP/create response")
	}

	if hostID == "" {
		if n, ok := localcache.GetNodesByIp(hostIP); ok && n != nil {
			hostID = n.ID()
		}
	}

	proxy := &proxytypes.SandboxProxyMap{
		HostID:             hostID,
		HostIP:             hostIP,
		SandboxID:          sandboxID,
		SandboxIP:          strings.TrimSpace(cubeRsp.GetSandboxIP()),
		SandboxPort:        "8080",
		CreatedAt:          strconv.FormatInt(time.Now().UnixNano(), 10),
		AllowPublicTraffic: true,
	}
	if prev, ok := getSandboxProxyMapFn(ctx, sandboxID); ok && prev != nil {
		proxy.AllowPublicTraffic = prev.AllowPublicTraffic
		proxy.TrafficAccessToken = prev.TrafficAccessToken
		proxy.MaskRequestHost = prev.MaskRequestHost
		if strings.TrimSpace(prev.CreatedAt) != "" {
			proxy.CreatedAt = prev.CreatedAt
		}
		if strings.TrimSpace(prev.SandboxPort) != "" {
			proxy.SandboxPort = prev.SandboxPort
		}
	}
	if proxy.SandboxIP == "" {
		return fmt.Errorf("cubelet create response missing SandboxIP")
	}

	if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil && cfg.CubeletConf.EnableExposedPort {
		ports := make(map[string]string, len(cubeRsp.GetPortMappings()))
		for _, m := range cubeRsp.GetPortMappings() {
			if m == nil {
				continue
			}
			ports[strconv.FormatInt(int64(m.GetContainerPort()), 10)] = strconv.FormatInt(int64(m.GetHostPort()), 10)
		}
		proxy.ContainerToHostPorts = ports
		if len(ports) == 0 {
			log.G(ctx).Warnf("resume: no port mapping in create response sandbox=%s", sandboxID)
		}
	}

	// Retry to ride out Cluster transport errors and short Redis failovers.
	bf := &wait.Backoff{Steps: 3, Duration: 100 * time.Millisecond, Factor: 2, Jitter: 0.3}
	if err := retry.DoWithBackoff(func() error { return rewriteSandboxProxyMapFn(ctx, proxy) }, bf); err != nil {
		return err
	}
	// Write back the new host; the publish echo only expired the entry.
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: proxy.HostID, HostIP: proxy.HostIP,
	})
	log.G(ctx).Infof("resume: refreshed proxy map sandbox=%s host=%s sandboxIP=%s ports=%v",
		sandboxID, hostIP, proxy.SandboxIP, proxy.ContainerToHostPorts)
	return nil
}

// validatePauseResumeVolumes ensures plugin volumes released at Pause still
// exist before Resume Create/Attach.
// Older and timed-out Pause bindings can be missing shared volumes.
func resumePluginVolumeIDs(savedIDs []string, spec *types.CreateCubeSandboxReq) ([]string, error) {
	if spec == nil {
		return savedIDs, nil
	}
	var mounts []pluginVolumeMountEntry
	if raw := spec.Annotations[AnnotationPluginVolumeMounts]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &mounts); err != nil {
			return nil, fmt.Errorf("cannot resume: invalid stored plugin volume mounts: %w", err)
		}
	}
	ids := append([]string(nil), savedIDs...)
	for _, mount := range mounts {
		ids = append(ids, strings.TrimSpace(mount.Name))
	}
	for _, v := range spec.Volumes {
		if v != nil && (v.VolumeSource == nil || v.VolumeSource.PluginVolume != nil) {
			ids = append(ids, v.Name)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func validatePauseResumeVolumes(volumeIDs []string) error {
	for _, vid := range volumeIDs {
		vid = strings.TrimSpace(vid)
		if vid == "" {
			continue
		}
		if _, err := resolveVolumeRecord(vid); err != nil {
			return fmt.Errorf("cannot resume: volume %s is unavailable (%w)", vid, err)
		}
	}
	return nil
}

// lookupPauseSnapshotID returns the Master-recorded pause snap id if any.
func lookupPauseSnapshotID(ctx context.Context, sandboxID string) string {
	if rec, err := pausesnap.GetBySandbox(ctx, sandboxID); err == nil && rec != nil {
		return rec.SnapshotID
	}
	return ""
}

// pauseBindingHost returns the node a pause binding points at.
func pauseBindingHost(ctx context.Context, sandboxID string) (string, string, bool) {
	if rec, err := pausesnap.GetBySandbox(ctx, sandboxID); err == nil && rec != nil && rec.NodeIP != "" {
		return rec.NodeID, rec.NodeIP, true
	}
	return "", "", false
}

// resumePlacement returns where Resume should Create. Same-node cases
// (XFS, S3 not remote-ready, host-mount) use the pause row's node and
// never consult the in-memory heartbeat cache. Only S3 remote=ready may
// leave the origin via restoreplace.Decide.
func resumePlacement(ctx context.Context, rec *pausesnap.Record, instanceType string, createReq *types.CreateCubeSandboxReq) (*restoreplace.Placement, error) {
	in := pauseResumePlacementInput(rec, instanceType, createReq)
	if in.PinToOrigin || !restoreplace.CanCrossNode(in.Backend, in.RemoteStatus) {
		return homeResumePlacement(rec), nil
	}
	return decidePauseResumePlacementFn(ctx, in)
}

func homeResumePlacement(rec *pausesnap.Record) *restoreplace.Placement {
	if rec == nil {
		return &restoreplace.Placement{}
	}
	return &restoreplace.Placement{
		NodeID:    strings.TrimSpace(rec.NodeID),
		NodeIP:    strings.TrimSpace(rec.NodeIP),
		CrossNode: false,
	}
}

func pauseResumePlacementInput(rec *pausesnap.Record, instanceType string, createReq *types.CreateCubeSandboxReq) restoreplace.Input {
	in := restoreplace.Input{
		InstanceType: instanceType,
		PinToOrigin:  createRequestHasHostMount(createReq),
	}
	if rec != nil {
		in.SnapshotID = rec.SnapshotID
		in.Backend = rec.Backend
		in.RemoteStatus = rec.RemoteStatus
		in.OriginNodeID = rec.NodeID
		in.OriginNodeIP = rec.NodeIP
		in.OriginHostFactsJSON = rec.OriginHostFactsJSON
		in.SourceMachineType = nodemeta.NodeMachineType(rec.NodeID, rec.NodeIP)
	}
	if createReq != nil && config.GetConfig() != nil {
		if reqRes, rerr := checkAndGetReqResource(createReq); rerr == nil {
			in.ReqRes = reqRes
		}
	}
	return in
}

const extInfoRemoteUUIDs = "remote_uuids"

func remoteUUIDsFromExtInfo(extInfo map[string][]byte) string {
	if len(extInfo) == 0 {
		return ""
	}
	return strings.TrimSpace(string(extInfo[extInfoRemoteUUIDs]))
}
