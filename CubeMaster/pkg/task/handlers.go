// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package task

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/retry"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapconcurrent"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/instancecache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	imagesv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// purgeDeletedRouteFn drops the CubeProxy caches of a destroyed sandbox, best
// effort. Overridable in tests.
var purgeDeletedRouteFn = cubeproxy.PurgeRouteCache

var evacuationFailoverPendingTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "cube_evacuation_failover_pending_reconcile_total",
	Help: "Evacuation failover tasks that retained a target with unverified create ownership.",
})

type taskHandler interface {
	HandleTask(ctx context.Context, t *Task) error
	SetMaxRetry(n int64)
	MaxRetry() int64
	SetLoopMaxRetry(n int64)
	LoopMaxRetry() int64

	SetLimiter(n int64)

	Acquire(ctx context.Context) error
	Release()
}

func (l *localTask) reportMetric() {
	var asyncTaskLenMax int64 = math.MinInt64
	recov.GoWithRecover(func() {
		ticker := time.NewTicker(config.GetConfig().Common.CollectMetricInterval)
		defer ticker.Stop()
		for range ticker.C {
			select {
			case <-l.stop:
				return
			case <-l.ctx.Done():
				return
			default:
			}

			recov.WithRecover(func() {
				v := int64(l.asyncTask.Len())
				if v > atomic.LoadInt64(&asyncTaskLenMax) {
					atomic.StoreInt64(&asyncTaskLenMax, v)
				}
			}, func(panicError interface{}) {
				CubeLog.WithContext(context.Background()).Fatalf("reportMetric panic:%v", panicError)
			})
		}
	}, func(panicError interface{}) {
		CubeLog.WithContext(context.Background()).Fatalf("reportMetric panic:%v", panicError)
	})

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	metricTrace := &CubeLog.RequestTrace{
		Caller: constants.CubeMasterServiceID,
		Callee: "metric",
	}
	for range ticker.C {
		if r := recover(); r != nil {
			CubeLog.Fatalf("reportMetric:%v", fmt.Errorf("panic: %v", r))
		}
		select {
		case <-l.ctx.Done():
			return
		case <-l.stop:
			return
		default:
		}

		if v := atomic.SwapInt64(&asyncTaskLenMax, 0); v > 0 {
			metricTrace.Action = "AsyncTask"
			metricTrace.RetCode = v
			CubeLog.Trace(metricTrace)
		}
	}
}

func (l *localTask) backoffRetryDelay(t *Task) {
	if t.delay == 0 {
		t.delay = l.initialDelay
	} else {
		maxDelay := time.Duration(config.GetConfig().CubeletConf.MaxDelayInSecond) * time.Second
		t.delay = time.Duration(float64(t.delay) * (1 + 0.8*rand.Float64()))
		if t.delay > maxDelay {
			t.delay = maxDelay
		}
	}
	if t.delay > 0 {
		time.Sleep(t.delay)
	}
	log.G(t.Ctx).Debugf("task_backoff_retry_delay: %v,loopRetry:%v,retries:%d", t.delay, t.loopRetry, t.retryTimes)
}

func (l *localTask) acquireTask(t *Task) error {
	handler, ok := l.handles[t.TaskType]
	if !ok {
		return errors.New("task type not found")
	}
	if err := handler.Acquire(t.Ctx); err != nil {
		l.backoffRetryDelay(t)
		// Re-queue for a later retry. AddAsyncTask is the only requeue path:
		// the queue worker records the returned error but never re-pushes, so
		// returning here both retries the task and stops workHandler from
		// running it and releasing a slot that was never acquired.
		if requeueErr := AddAsyncTask(t); requeueErr != nil {
			// The task is now dropped for real and the caller already got a
			// 2xx. Nothing else retries it, so this must not fail silently.
			log.G(t.Ctx).Errorf("async task %s sandbox=%s dropped: acquire failed: %v, re-queue failed: %v", t.TaskType, t.SandBoxID(), err, requeueErr)
			return fmt.Errorf("acquire %s task: %w; re-queue: %v", t.TaskType, err, requeueErr)
		}
		return err
	}
	return nil
}

func (l *localTask) workHandler(data interface{}) (err error) {
	t, ok := data.(*Task)
	if !ok {
		return errors.New("task data type error")
	}
	t.start = time.Now()
	if err := l.acquireTask(t); err != nil {
		// The queue worker only funnels this error into a size-1, unconsumed
		// errCh, so without this line an acquire failure is invisible beyond a
		// Debug backoff log.
		log.G(t.Ctx).Warnf("async task %s sandbox=%s not acquired, re-queued for retry: %v", t.TaskType, t.SandBoxID(), err)
		return err
	}

	recov.GoWithRecover(func() {
		defer l.handles[t.TaskType].Release()
		_ = handleTask(t)
	})
	return nil
}

func reportMetric(t *Task, err error) {

	status, _ := ret.FromError(err)
	rt := CubeLog.GetTraceInfo(t.Ctx).DeepCopy()
	rt.Callee = constants.CubeLet
	rt.Cost = time.Since(t.start)
	rt.RetCode = int64(status.Code())
	rt.InstanceType = t.InsType()
	if rt.RetCode == int64(errorcode.ErrorCode_MasterRateLimitedError) ||
		rt.RetCode == int64(errorcode.ErrorCode_ConnHostFailed) {

		rt.RetCode = int64(errorcode.ErrorCode_ReqCubeAPIFailed)
	}
	rt.CalleeEndpoint = t.CallEp
	rt.CalleeAction = string(t.TaskType)
	CubeLog.Trace(rt)
}

func handleTask(t *Task) error {
	handler, ok := l.handles[t.TaskType]
	if !ok {
		return errors.New("task type not found")
	}

	var err error
	retry := false
	defer func() {
		if !retry {
			reportMetric(t, err)
			switch t.TaskType {
			case DestroySandbox:
			case UpdateSandbox:
				updateSandboxTaskResult(t, err)
			}
		}
	}()

	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			log.G(t.Ctx).Fatalf("HandleTask:%v,delay:%v,retries:%d,err:%v", t.TaskType, t.delay, t.retryTimes, err.Error())
		}
	}()

	if err = handler.HandleTask(t.Ctx, t); err != nil {
		if status, ok := ret.FromError(err); ok {
			if errorcode.IsRetryCode(status.Code()) {

				t.loopRetry = false
				t.retryTimes++
				if t.retryTimes <= handler.MaxRetry() {
					l.backoffRetryDelay(t)
					AddAsyncTask(t)
					retry = true
				} else {
					log.G(t.Ctx).Errorf("task_backoff_retry_delay: %v,loopRetry:%v,retries:%d,exceed:%v", t.delay, t.loopRetry,
						t.retryTimes, err.Error())
				}
				return err
			}

			if errorcode.IsLoopRetryCode(status.Code()) {

				t.loopRetry = true
				t.retryTimes++
				if t.retryTimes <= handler.LoopMaxRetry() {
					l.backoffRetryDelay(t)
					AddAsyncTask(t)
					retry = true
				} else {
					log.G(t.Ctx).Errorf("task_backoff_retry_delay: %v,loopRetry:%v,retries:%d,exceed:%v", t.delay, t.loopRetry,
						t.retryTimes, err.Error())
					noteEvacuationFailoverExhausted(t, err)
				}
				return err
			}
		}
	}
	return nil
}

func noteEvacuationFailoverExhausted(t *Task, err error) {
	if t == nil || !t.EvacuationFailover {
		return
	}
	evacuationFailoverPendingTotal.Inc()
	log.G(t.Ctx).Warnf("evacuation failover retries exhausted: sandboxID=%s nodeID=%s err=%v",
		t.SandboxID, t.NodeID, err)
}

type DestroySandboxTaskHandler struct {
	wrapconcurrent.ConcurrentHandle
}

var cubeletAddrFn = cubelet.GetCubeletAddr

// resolveTaskCallEp refreshes the Cubelet endpoint from localcache when NodeID
// is set so queued/retried tasks follow compute-node IP changes. When NodeID is
// explicitly present but missing from localcache, it fails closed (ok=false)
// instead of dialing a potentially recycled legacy IP.
func resolveTaskCallEp(t *Task) (string, string, bool) {
	if t.NodeID != "" {
		if n, ok := localcache.GetNode(t.NodeID); ok && n.IP != "" {
			return cubeletAddrFn(n.IP), n.IP, true
		}
		return "", "", false
	}
	return t.CallEp, taskEndpointIP(t.CallEp), true
}

func taskEndpointIP(endpoint string) string {
	hostIP, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return endpoint
	}
	return hostIP
}

func (h *DestroySandboxTaskHandler) HandleTask(ctx context.Context, t *Task) error {
	req, ok := t.Request.(*cubebox.DestroyCubeSandboxRequest)
	if !ok {
		return nil
	}

	killReason := webhook.KillReasonFromContext(ctx)
	skipped := false
	err := sandboxlock.WithLock(ctx, req.GetSandboxID(), sandboxlock.Options{
		Value: "delete",
		TTL:   sandboxlock.DeleteTTL,
	}, func(ctx context.Context) error {
		ctx = context.WithoutCancel(ctx)
		if t.EvacuationFailover {
			skipped = true
			return checkEvacuationFailover(ctx, t, req)
		}
		callEp, hostIP, nodeFound := resolveTaskCallEp(t)
		nodeOK := nodeFound
		if t.NodeID == "" {
			_, nodeOK = localcache.GetNodesByIp(hostIP)
		}
		// Recompute inside the lock: the queued task may predate a move.
		nodeLost := taskNodeMarkedDown(t.NodeID, hostIP)
		authNodeID := t.NodeID

		switch {
		case t.CreateFailover:
			// The failed create's explicit target is authoritative.
		case t.NodeLostTarget:
			evacuated, known := taskEvacuatedToLiveNode(ctx, req.GetSandboxID(), t.NodeID, hostIP)
			if !known {
				// Inconclusive route: fail closed; never delete a live route.
				return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError,
					"node-lost cleanup of %s: route read inconclusive, retry later", req.GetSandboxID())
			}
			if evacuated {
				log.G(ctx).Infof("delete: sandbox %s already moved off the lost node %s; skipping",
					req.GetSandboxID(), hostIP)
				skipped = true
				return nil
			}
			nodeLost = true
		default:
			if authID, authIP, state := taskAuthoritativeHost(ctx, req.GetSandboxID()); state == localcache.RouteReadFound {
				hostIP = authIP
				callEp = cubeletAddrFn(authIP)
				authNodeID = authID
				nodeLost = taskNodeMarkedDown(authNodeID, hostIP)
				_, nodeOK = localcache.LookupNode(authNodeID, hostIP)
			}
		}
		if nodeLost && (strings.TrimSpace(killReason) == "" || killReason == "request") {
			killReason = webhook.KillReasonNodeLost
		}

		if nodeLost {
			// Node unreachable: drop the pause binding; skip shared cleanup if a
			// cross-node RESUMING binding is still live on another node.
			if releaseNodeLostPauseBinding(ctx, req.GetSandboxID(), authNodeID, hostIP) {
				skipped = true
				return nil
			}
		} else {
			pauseRec, recErr := pausesnap.GetBySandbox(ctx, req.GetSandboxID())
			if recErr != nil && !errors.Is(recErr, pausesnap.ErrNotFound) {
				return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError, "%s", recErr.Error())
			}
			// Destroy any remnant before deleting the pause record so a failure can be retried.
			if pauseRec != nil && strings.TrimSpace(pauseRec.SnapshotID) != "" {
				if err := pausesnap.DestroyCrossNodeRemnant(ctx, req, pauseRec, authNodeID, hostIP); err != nil {
					log.G(ctx).Errorf("destroy cross-node resume remnant fail:%+v", err)
					return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError,
						"destroy cross-node resume remnant: %s", err.Error())
				}
			}
			handled, err := pausesnap.TryDeletePausedWithRecord(
				ctx, req.GetRequestID(), req.GetSandboxID(), hostIP, pauseRec)
			if err != nil {
				log.G(ctx).Errorf("delete paused sandbox fail:%+v", err)
				return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError, "%s", err.Error())
			}
			if t.CreateFailover && !handled && !nodeOK {
				return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError,
					"create failover node %s is missing from cache for sandbox %s", hostIP, req.GetSandboxID())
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

					return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError, "%s", err.Error())
				}
				if rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success &&
					rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_OK {
					log.G(ctx).Errorf("Destroy error:%+v", rsp)
					return ret.Errorf(errorcode.MasterCode(rsp.GetRet().GetRetCode()), "%s", rsp.GetRet().GetRetMsg())
				}
				// Apply any node-level volume ref-count transitions (1→0) reported by
				// Cubelet so the volume DB releases the reference held by this node.
				volrefcount.ApplyFromExtInfo(ctx, rsp.GetExtInfo())
			}
		}

		if t.InsType() == cubebox.InstanceType_cubebox.String() {
			err := localcache.DeleteSandboxProxyMap(ctx, req.GetSandboxID())
			if err != nil {

				log.G(ctx).Errorf("DeleteSandboxProxyMap:%+v", err)
				return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError, "DeleteSandboxProxyMap failed: %s", err.Error())
			}
			// Same reason as sandbox.purgeDeletedSandboxRoute: the destroyed
			// sandbox's addresses may go to another sandbox, and nothing else
			// purges a cache entry of a route that no longer exists.
			if err := purgeDeletedRouteFn(ctx, req.GetSandboxID(), hostIP); err != nil {
				log.G(ctx).Errorf("destroy: purge CubeProxy cache of sandbox %s: %v", req.GetSandboxID(), err)
			}
			localcache.TombstoneSandboxCache(req.GetSandboxID())
			if err := runAfterDestroyTaskSuccessHook(ctx, req.GetSandboxID()); err != nil {
				log.G(ctx).Warnf("release snapshot runtime refs after destroy failed: %v", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if skipped {
		return nil
	}
	if lifecyclePublisher.Enabled() && t.InsType() == cubebox.InstanceType_cubebox.String() {
		lifecyclePublisher.PublishContext(ctx, webhook.TypeKilled, req.GetSandboxID(), "", webhook.LifecycleFields{KillReason: killReason})
	}
	return nil
}

// checkEvacuationFailover runs under the sandbox lock. A failed rebuild shares
// the original sandbox's ID and metadata, even if it reached a different node.
// It never destroys the target; it republishes a confirmed route so a retry
// can adopt the instance.
func checkEvacuationFailover(ctx context.Context, t *Task, req *cubebox.DestroyCubeSandboxRequest) error {
	sandboxID := req.GetSandboxID()
	placement, err := sandboxspec.GetPlacement(ctx, sandboxID)
	if err != nil {
		return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError,
			"evacuation failover for sandbox %s: placement unknown: %v", sandboxID, err)
	}
	if !placement.Found {
		log.G(ctx).Infof("evacuation failover: sandbox %s has no placement; not republishing a route", sandboxID)
		return nil
	}

	targetID, targetIP := evacuationFailoverTarget(t)
	if movedElsewhere(placement, t.EvacuationSourceNodeID, t.NodeID, targetID, targetIP) {
		log.G(ctx).Infof("evacuation failover: sandbox %s already recorded on %s; leaving its route", sandboxID, placement.HostID)
		return nil
	}
	if t.EvacuationPendingProxy == nil {
		if placementOnTarget(placement, t.NodeID, targetID, targetIP) {
			log.G(ctx).Infof("evacuation failover: sandbox %s already recorded on %s; keeping the instance", sandboxID, targetID)
			return nil
		}
		evacuationFailoverPendingTotal.Inc()
		log.G(ctx).Warnf("evacuation failover pending reconciliation: sandboxID=%s nodeID=%s endpoint=%s requestID=%s; attempt ownership unverified, keeping instance and route",
			sandboxID, t.NodeID, t.CallEp, req.GetRequestID())
		return nil
	}

	target, ok := evacuationTargetNode(t.NodeID, targetIP)
	if !ok || target.IsMarkedDown() {
		evacuationFailoverPendingTotal.Inc()
		log.G(ctx).Warnf("evacuation failover: sandbox %s target %s is missing or down; keeping the instance without republishing", sandboxID, targetID)
		return nil
	}
	liveIP := target.IP
	if liveIP == "" {
		liveIP = targetIP
	}
	current, state := localcache.ReadProxyRoute(ctx, sandboxID)
	switch state {
	case localcache.RouteReadFound:
		if localcache.RouteTargetsNode(current, target.ID(), liveIP) {
			log.G(ctx).Infof("evacuation failover: sandbox %s already has a dial route to %s", sandboxID, target.ID())
			return nil
		}
	case localcache.RouteReadInconclusive:
		return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError,
			"evacuation failover for sandbox %s: route read inconclusive", sandboxID)
	}

	proxy := t.EvacuationPendingProxy
	if id := target.ID(); id != "" {
		proxy.HostID = id
	}
	if liveIP != "" {
		proxy.HostIP = liveIP
	}
	evictions, err := localcache.ClaimSandboxProxyMap(ctx, proxy)
	purgeEvacuationRouteEvictions(ctx, evictions)
	localcache.PublishSandboxRouteInvalidate(ctx, sandboxID)
	if err != nil {
		return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError,
			"evacuation failover for sandbox %s: republish route: %v", sandboxID, err)
	}
	log.G(ctx).Infof("evacuation failover: republished route for sandbox %s to %s (%s)", sandboxID, proxy.HostID, proxy.HostIP)
	return nil
}

func evacuationFailoverTarget(t *Task) (targetID, targetIP string) {
	targetIP = taskEndpointIP(t.CallEp)
	targetID = t.NodeID
	if proxy := t.EvacuationPendingProxy; proxy != nil {
		if proxy.HostID != "" {
			targetID = proxy.HostID
		}
		if proxy.HostIP != "" {
			targetIP = proxy.HostIP
		}
	}
	if targetID == "" {
		targetID = targetIP
	}
	return targetID, targetIP
}

func placementOnTarget(placement sandboxspec.Placement, nodeID, targetID, targetIP string) bool {
	if !placement.Found {
		return false
	}
	if placement.HostID != "" && targetID != "" && placement.HostID == targetID {
		return true
	}
	if targetIP == "" || placement.HostIP != targetIP {
		return false
	}
	// Legacy rows may identify the node only by IP.
	return placement.HostID == "" || nodeID == "" || targetID == ""
}

// movedElsewhere reports a placement that is neither the source nor this target.
// An empty source skips the check.
func movedElsewhere(placement sandboxspec.Placement, sourceID, nodeID, targetID, targetIP string) bool {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" || !placement.Found || placementOnTarget(placement, nodeID, targetID, targetIP) {
		return false
	}
	host := strings.TrimSpace(placement.HostID)
	if host == "" {
		host = strings.TrimSpace(placement.HostIP)
	}
	return host != "" && host != sourceID
}

func evacuationTargetNode(nodeID, nodeIP string) (*node.Node, bool) {
	if nodeID != "" {
		n, ok := localcache.GetNode(nodeID)
		return n, ok && n != nil
	}
	if nodeIP != "" {
		n, ok := localcache.GetNodesByIp(nodeIP)
		return n, ok && n != nil
	}
	return nil, false
}

func purgeEvacuationRouteEvictions(ctx context.Context, evictions []localcache.RouteEviction) {
	seen := make(map[string]struct{}, len(evictions))
	for _, ev := range evictions {
		if ev.SandboxID == "" {
			continue
		}
		if _, ok := seen[ev.SandboxID]; ok {
			continue
		}
		seen[ev.SandboxID] = struct{}{}
		if err := purgeDeletedRouteFn(ctx, ev.SandboxID, ev.NodeIP); err != nil {
			log.G(ctx).Errorf("evacuation failover: purge CubeProxy cache of displaced sandbox %s: %v", ev.SandboxID, err)
		}
	}
}

// taskNodeMarkedDown reports the node's down disposition.
func taskNodeMarkedDown(nodeID, hostIP string) bool {
	if nodeID != "" {
		if n, ok := localcache.GetNode(nodeID); ok && n != nil {
			return n.IsMarkedDown()
		}
		return false
	}
	if n, ok := localcache.GetNodesByIp(hostIP); ok && n != nil {
		return n.IsMarkedDown()
	}
	return false
}

// taskAuthoritativeHost reads the shared route under the breaker.
func taskAuthoritativeHost(ctx context.Context, sandboxID string) (hostID, hostIP string, state localcache.RouteReadState) {
	pm, state := localcache.ReadProxyRoute(ctx, sandboxID)
	if state != localcache.RouteReadFound {
		return "", "", state
	}
	hostID, hostIP = localcache.ResolveNodeIdentity(pm.HostID, pm.HostIP)
	return hostID, hostIP, localcache.RouteReadFound
}

// taskEvacuatedToLiveNode reports whether the route names a node other than the
// lost one. known=false means the read was inconclusive.
func taskEvacuatedToLiveNode(ctx context.Context, sandboxID, lostNodeID, lostHostIP string) (evacuated, known bool) {
	hostID, hostIP, state := taskAuthoritativeHost(ctx, sandboxID)
	switch state {
	case localcache.RouteReadInconclusive:
		return false, false
	case localcache.RouteReadGone:
		// Only the pause binding remains; there is no live route to protect.
		return false, true
	}
	sameNode := false
	switch {
	case hostID != "" && lostNodeID != "":
		sameNode = hostID == lostNodeID
	case lostHostIP != "":
		sameNode = hostIP == lostHostIP
	}
	if sameNode {
		return false, true
	}
	if n, ok := localcache.LookupNode(hostID, hostIP); !ok || n == nil || !n.Healthy || n.IsMarkedDown() {
		// A heartbeat flap must not delete a live route.
		log.G(ctx).Warnf("delete: sandbox %s routes to %s (%s), which is not healthy; "+
			"skipping the node-lost cleanup anyway", sandboxID, hostID, hostIP)
	}
	return true, true
}

type CreateImageTaskHandler struct {
	wrapconcurrent.ConcurrentHandle
}

func (h *CreateImageTaskHandler) HandleTask(ctx context.Context, t *Task) error {
	req, ok := t.Request.(*imagesv1.CreateImageRequest)
	if !ok {
		return nil
	}

	callEp, _, ok := resolveTaskCallEp(t)
	if !ok {
		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "node %s not found", t.NodeID)
	}
	rsp, err := cubelet.CreateImage(ctx, callEp, req)
	defer func() {
		if log.IsDebug() {
			log.G(ctx).Debugf("CreateImage_rsp:%+v", utils.InterfaceToString(rsp))
		}
	}()
	if err != nil {
		log.G(ctx).Errorf("CreateImage fail:%+v", err)

		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "%s", err.Error())
	}
	if rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success &&
		rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_OK {
		return ret.Errorf(errorcode.MasterCode(rsp.GetRet().GetRetCode()), "%s", rsp.GetRet().GetRetMsg())
	}
	return nil
}

type DeleteImageTaskHandler struct {
	wrapconcurrent.ConcurrentHandle
}

func (h *DeleteImageTaskHandler) HandleTask(ctx context.Context, t *Task) error {
	req, ok := t.Request.(*imagesv1.DestroyImageRequest)
	if !ok {
		return nil
	}

	callEp, _, ok := resolveTaskCallEp(t)
	if !ok {
		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "node %s not found", t.NodeID)
	}
	rsp, err := cubelet.DeleteImage(ctx, callEp, req)
	defer func() {
		if log.IsDebug() {
			log.G(ctx).Debugf("DeleteImage_rsp:%+v", utils.InterfaceToString(rsp))
		}
	}()
	if err != nil {
		log.G(ctx).Errorf("DeleteImage fail:%+v", err)

		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "%s", err.Error())
	}

	if rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success &&
		rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_OK {
		return ret.Errorf(errorcode.MasterCode(rsp.GetRet().GetRetCode()), "%s", rsp.GetRet().GetRetMsg())
	}
	return nil
}

type UpdateSandboxTaskHandler struct {
	wrapconcurrent.ConcurrentHandle
}

func (h *UpdateSandboxTaskHandler) HandleTask(ctx context.Context, t *Task) error {
	req, ok := t.Request.(*cubebox.UpdateCubeSandboxRequest)
	if !ok {
		return nil
	}

	ins, err := instancecache.GetInstandesByInsID(ctx, t.InstanceID)
	if err != nil {
		if err == instancecache.ErrorKeyNotFound {
			return ret.Errorf(errorcode.ErrorCode_NotFound, "%s", err.Error())
		}
		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "%s", err.Error())
	}

	action := req.GetAnnotations()[constants.CubeAnnotationsUpdateAction]
	switch action {
	case constants.UpdateActionAddDevice:

		if ins.InstanceState == constants.InstanceStatePending {

			return ret.Errorf(errorcode.ErrorCode_MasterRateLimitedError, "InstanceState is valid:[%s]", ins.InstanceState)
		}
	case constants.UpdateActionRemoveDevice:
	default:
		return ret.Errorf(errorcode.ErrorCode_Unknown, "action is valid:[%s]", action)
	}

	callEp, _, ok := resolveTaskCallEp(t)
	if !ok {
		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "node %s not found", t.NodeID)
	}
	rsp, err := cubelet.Update(ctx, callEp, req)
	defer func() {
		if log.IsDebug() {
			log.G(ctx).Errorf("Update_rsp:%+v", utils.InterfaceToString(rsp))
		}
	}()
	if err != nil {
		log.G(ctx).Errorf("Update fail,retry:%+v", err)

		return ret.Errorf(errorcode.ErrorCode_ConnHostFailed, "%s", err.Error())
	}

	if rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success &&
		rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_OK {
		return ret.Errorf(errorcode.MasterCode(rsp.GetRet().GetRetCode()), "%s", rsp.GetRet().GetRetMsg())
	}
	return nil
}

func updateSandboxTaskResult(t *Task, result error) error {
	taskInfo := &basetypes.DescribeTaskMap{
		TaskID:    t.DescribeTaskID,
		Status:    constants.TaskStatusSuccess,
		ErrorCode: 0,
	}

	if result != nil {

		taskInfo.Status = constants.TaskStatusFailed
		taskInfo.ErrorCode = -1
		taskInfo.ErrorMessage = result.Error()
	}
	if err := retry.DoWithBackoff(func() error {
		return localcache.SetDescribeTask(t.Ctx, taskInfo)
	}, nil); err != nil {
		log.G(t.Ctx).Fatalf("updateSandboxTaskResult fail:%s", err)
		return err
	}
	return nil
}
