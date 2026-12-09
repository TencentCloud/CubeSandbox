// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/affinity"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/createoperation"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

var setSandboxProxyMapFn = publishSandboxProxyMap
var getSandboxProxyMapFn = localcache.GetSandboxProxyMap
var readEvacuationProxyRouteFn = localcache.ReadProxyRoute

// publishSandboxRouteInvalidateFn broadcasts a cross-replica route expiry.
var publishSandboxRouteInvalidateFn = localcache.PublishSandboxRouteInvalidate

// JFSTemplateVariantResolver verifies that the variant selected for a
// target host-fact class was built successfully. Templatecenter wires the DB
// lookup during CubeMaster initialization.
type JFSTemplateVariantResolver func(ctx context.Context, templateID, variantID string) (string, error)

var jfsTemplateVariantResolver JFSTemplateVariantResolver

func SetJFSTemplateVariantResolver(resolver JFSTemplateVariantResolver) {
	jfsTemplateVariantResolver = resolver
}

// ReplicaComponentVersions holds component versions recorded on a ready replica.
type ReplicaComponentVersions struct {
	GuestImage string
	Agent      string
	Kernel     string
	Shim       string
}

// TemplateReplicaComponentResolver looks up component versions for the
// scheduled node's ready replica (or matched shared-remote variant replica).
type TemplateReplicaComponentResolver func(
	ctx context.Context, templateID, nodeID, variantID string, allowAnyReady bool,
) (ReplicaComponentVersions, bool, error)

var templateReplicaComponentResolver TemplateReplicaComponentResolver

func SetTemplateReplicaComponentResolver(resolver TemplateReplicaComponentResolver) {
	templateReplicaComponentResolver = resolver
}

var replicaComponentVersionKeys = [4]string{
	constants.CubeAnnotationComponentCubeImageVersion,
	constants.CubeAnnotationComponentCubeAgentVersion,
	constants.CubeAnnotationComponentCubeKernelVersion,
	constants.CubeAnnotationComponentCubeShimVersion,
}

const (
	createDispatchPending int32 = iota
	createDispatchStarted
	createDispatchAborted
)

type createSandboxContext struct {
	volumeGuarded         bool
	volumeAdmissionFailed bool
	failoverTask          *task.Task
	dispatchState         atomic.Int32
	selctx                *selctx.SelectorCtx
	directHost            bool
	selectHost            *node.Node
	startTime             time.Time
	endTime               time.Time
	cubeletStartTime      time.Time
	cubeletEndTime        time.Time
	startHandleTime       time.Time

	retryCost time.Duration
	ctx       context.Context
	done      chan struct{}
	cancel    context.CancelFunc

	setMasterRspOnce sync.Once
	hasSetRet        bool
	masterRsp        *types.CreateCubeSandboxRes
	cubeletReq       *cubebox.RunCubeSandboxRequest
	cubeletRsp       *cubebox.RunCubeSandboxResponse

	baseComponentVersions map[string]string

	cubeletRspPorts map[string]string

	retryTimes int64

	loopRetry bool
	delay     time.Duration

	reschedule bool

	// Per-step costs of the post-create write phase, measured
	// independently so dealMetric can emit cubemaster-post-redis /
	// cubemaster-post-spec traces. They stay zero on retry / failure
	// paths and we only emit a trace when the corresponding op ran.
	redisCost time.Duration
	specCost  time.Duration

	// Set when an evacuation route write fails after Create; the failover
	// task republishes it instead of destroying the target.
	pendingEvacuationProxy *proxytypes.SandboxProxyMap
	evacuationSourceNodeID string

	queueSpan    trace.Span
	queueSpanEnd sync.Once
}

func (c *createSandboxContext) endQueueSpan() {
	if c.queueSpan == nil {
		return
	}
	c.queueSpanEnd.Do(func() { c.queueSpan.End() })
}

type createOriginRequestKey struct{}

// withCreateOriginRequest stashes the original CreateCubeSandboxReq onto the
// context so dealSuccResult can hand it to the post-create hook without
// threading a new field through the createSandboxContext struct.
func withCreateOriginRequest(ctx context.Context, req *types.CreateCubeSandboxReq) context.Context {
	if ctx == nil || req == nil {
		return ctx
	}
	return context.WithValue(ctx, createOriginRequestKey{}, req)
}

func createOriginRequestFromContext(ctx context.Context) *types.CreateCubeSandboxReq {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(createOriginRequestKey{}).(*types.CreateCubeSandboxReq)
	return v
}

type evacuationReplayKey struct{}

func withEvacuationReplay(ctx context.Context) context.Context {
	return context.WithValue(ctx, evacuationReplayKey{}, true)
}

type evacuationPriorRouteKey struct{}

type evacuationPriorRoute struct {
	state        localcache.RouteReadState
	route        *proxytypes.SandboxProxyMap
	sourceNodeID string
}

// withEvacuationPriorRoute carries the pre-create route for replay and failover.
func withEvacuationPriorRoute(ctx context.Context, sourceNodeID string, route *proxytypes.SandboxProxyMap, state localcache.RouteReadState) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, evacuationPriorRouteKey{}, evacuationPriorRoute{
		state:        state,
		route:        route,
		sourceNodeID: sourceNodeID,
	})
}

func evacuationPriorRouteFromContext(ctx context.Context) (evacuationPriorRoute, bool) {
	if ctx == nil {
		return evacuationPriorRoute{}, false
	}
	v, ok := ctx.Value(evacuationPriorRouteKey{}).(evacuationPriorRoute)
	return v, ok
}

// IsEvacuationReplay reports an evacuation rebuild, which must not rewrite
// the durable spec or lifecycle timeout.
func IsEvacuationReplay(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(evacuationReplayKey{}).(bool)
	return v
}

func CreateSandbox(ctx context.Context, req *types.CreateCubeSandboxReq) (rsp *types.CreateCubeSandboxRes) {
	ctx = withCreateOriginRequest(ctx, req)
	keyed := createoperation.FromContext(ctx) != nil
	rsp = &types.CreateCubeSandboxRes{
		RequestID: req.RequestID,
		ExtInfo:   map[string]string{},
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_MasterInternalError),
			RetMsg:  errorcode.ErrorCode_MasterInternalError.String(),
		},
	}

	startTime := time.Now()
	createCtx := &createSandboxContext{
		ctx:        ctx,
		startTime:  startTime,
		masterRsp:  rsp,
		reschedule: true,
		retryCost:  time.Duration(0),
	}
	// Seal queued work before handing the response to callers. A cancellation
	// alone cannot prove that a scheduler worker has not crossed the RPC boundary.
	defer func() { rsp.CreateNotStarted = createCtx.abortUndispatchedCreate() }()
	// Record the create attempt on every return path (mock / param failure
	// included); endTime stays zero on early returns and the helper falls
	// back to now. The profile label reflects the pipeline that actually
	// served the request once scheduling ran.
	defer func() {
		if rsp != createCtx.masterRsp {
			return
		}
		scheduler.ObserveSandboxCreate(scheduler.ProfileNameOf(createCtx.selctx),
			rsp.Ret.RetCode == int(errorcode.ErrorCode_Success), startTime, createCtx.endTime)
	}()
	if log.IsDebug() {
		log.G(ctx).Debugf("CreateSandbox:%s", SafePrintCreateCubeSandboxReq(req))
	} else {
		log.G(ctx).Infof("CreateSandbox:%s", simplePrintCreateCubeSandboxReq(req))
	}

	defer func() {
		if rsp != createCtx.masterRsp {
			return
		}
		createCtx.setProbeInfo()
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			msg := ""
			if !filterErrMsg(rsp.Ret.RetCode) {
				msg = utils.InterfaceToString(rsp)
			}
			log.G(ctx).WithFields(map[string]interface{}{
				"RetCode": int64(rsp.Ret.RetCode),
			}).Errorf("CreateSandbox_rsp fail:%+v", msg)
		} else {
			log.G(ctx).Infof("CreateSandbox_rsp:%s", safePrintCreateCubeSandboxRes(rsp))
		}
	}()

	if config.GetConfig().Common.MockCreateDirect {
		if keyed {
			createCtx.setMasterRsp(createoperation.Unavailable, "idempotent create requires node dispatch")
			return
		}
		createCtx.setMasterRsp(int(errorcode.ErrorCode_Success), "")
		time.Sleep(time.Duration(1+rand.Intn(5)) * time.Millisecond)
		return
	}

	if err := createCtx.newContext(ctx, req); err != nil {
		err, _ := ret.FromError(err)
		createCtx.setMasterRsp(int(err.Code()), err.Message())
		return
	}

	if config.GetConfig().Common.MockCreateDirectHandle {
		createCtx.Handle()
	} else {
		_, createCtx.queueSpan = telemetry.Start(ctx, telemetry.SpanCreateQueue,
			trace.WithAttributes(attribute.String(telemetry.AttrInstanceType, req.InstanceType)))
		// The worker ends this span; the defer covers cancellation before pickup.
		defer createCtx.endQueueSpan()
		scheduler.AddBufferTask(createCtx, req.InstanceType)
	}
	if keyed {
		defer createCtx.cancel()
		select {
		case <-createCtx.done:
		case <-createCtx.ctx.Done():
			select {
			case <-createCtx.done:
				// Prefer a result that completed at the deadline.
			default:
				// The worker can still be unwinding. Return a separate response
				// so it can finish without racing the HTTP result.
				return &types.CreateCubeSandboxRes{RequestID: req.RequestID, Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: "sandbox create deadline exceeded",
				}}
			}
		}
	} else {
		createCtx.Wait()
	}
	createCtx.endTime = time.Now()

	go createCtx.dealMetric()
	return
}

func (c *createSandboxContext) Wait() {
	defer c.cancel()
	select {
	case <-c.done:
	case <-c.ctx.Done():

		code := int(errorcode.ErrorCode_ReqCubeAPIFailed)
		if errors.Is(c.ctx.Err(), context.Canceled) {
			code = int(errorcode.ErrorCode_ClientCancel)
		}
		c.setMasterRsp(code, fmt.Sprintf("%v", c.ctx.Err()))
	}
}

func (c *createSandboxContext) Handle() {
	c.startHandleTime = time.Now()
	c.endQueueSpan()
	defer func() {
		if r := recover(); r != nil {
			log.G(c.ctx).Fatalf("Handle panic:%+v", string(debug.Stack()))
			c.setMasterRsp(int(errorcode.ErrorCode_ReqCubeAPIFailed), "panic fatal error")
		} else {
			code := clientVisibleCreateCode(int(c.cubeletRsp.GetRet().GetRetCode()))
			c.setMasterRsp(code, c.cubeletRsp.GetRet().GetRetMsg())
		}

		close(c.done)

		c.failover()
	}()

	c.handleCubelet()
}

func (c *createSandboxContext) handleCubelet() {

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		if er := c.schedule(); er != nil {
			err, _ := ret.FromError(er)
			c.setMasterRsp(int(err.Code()), err.Message())
			return
		}
		if c.selectHost.HostIP() == "" {
			c.setMasterRsp(int(errorcode.ErrorCode_DBError), "HostIP is empty")
			return
		}

		// Final cordon gate on this replica before Cubelet Create.
		if err := c.refreshAndAdmitHost(); err != nil {
			if c.directHost {
				status, _ := ret.FromError(err)
				c.setMasterRsp(int(status.Code()), status.Message())
				return
			}
			c.selctx.AddLastBadNode(c.selectHost)
			c.reschedule = true
			status, _ := ret.FromError(err)
			scheduler.RecordReschedule(scheduler.ProfileNameOf(c.selctx), status.Code())
			log.G(c.ctx).Warnf("selected host blocked by scheduling admission, reschedule host=%s err=%v",
				c.selectHost.ID(), err)
			continue
		}
		if err := c.bindJFSTemplateVariant(); err != nil {
			if c.directHost {
				status, _ := ret.FromError(err)
				c.setMasterRsp(int(status.Code()), status.Message())
				return
			}
			c.selctx.AddLastBadNode(c.selectHost)
			c.reschedule = true
			log.G(c.ctx).Warnf("selected host cannot resolve JFS template variant, reschedule host=%s err=%v",
				c.selectHost.ID(), err)
			continue
		}
		c.bindTemplateReplicaComponentVersions()

		retry := c.callCubelet()
		if c.volumeAdmissionFailed {
			return
		}
		if retry {
			c.retryCost += c.cubeletEndTime.Sub(c.cubeletStartTime)
			c.retryTimes++
			scheduler.RecordReschedule(scheduler.ProfileNameOf(c.selctx),
				errorcode.MasterCode(c.cubeletRsp.GetRet().GetRetCode()))

			if c.cubeletRsp != nil && c.cubeletRsp.GetRet() != nil &&
				errorcode.IsCircutBreakCode(errorcode.MasterCode(c.cubeletRsp.GetRet().GetRetCode())) {
				c.selctx.AddLastBadNode(c.selectHost)
			}
			continue
		}

		c.dealSuccResult()
		return
	}
}

// bindJFSTemplateVariant resolves a template ID to the shared-remote (JFS or
// Cubestor) package built for the selected node's restore-compatibility class.
// Legacy templates carry no variant policy and keep their original ID.
func (c *createSandboxContext) bindJFSTemplateVariant() error {
	if c == nil || c.cubeletReq == nil || c.selectHost == nil {
		return nil
	}
	annotations := c.cubeletReq.GetAnnotations()
	if annotations == nil {
		return nil
	}
	delete(annotations, constants.CubeAnnotationJFSTemplateVariantID)
	if !constants.IsSharedRemoteBackend(annotations[constants.CubeAnnotationStorageBackend]) ||
		annotations[constants.CubeAnnotationJFSTemplateVariantPolicy] != hostcompat.VariantPolicyV1 {
		return nil
	}
	logicalID := strings.TrimSpace(annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	if logicalID == "" {
		return nil
	}
	if jfsTemplateVariantResolver == nil {
		return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
			"JFS template variant resolver is not initialized")
	}
	rootfsOnly := strings.EqualFold(strings.TrimSpace(annotations[constants.CubeAnnotationRestoreRootfsOnly]), "true")
	var variantID string
	var hasHostFacts bool
	if c.selectHost.HostFacts != nil {
		variantID, _, hasHostFacts = hostcompat.TemplateVariantID(
			logicalID,
			c.selectHost.HostFacts.CPUIDHash,
			c.selectHost.HostFacts.HostKernelRelease,
		)
	}
	if !hasHostFacts {
		if !rootfsOnly {
			if c.selectHost.HostFacts == nil {
				return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
					"node %s has no host facts for JFS template %s", c.selectHost.ID(), logicalID)
			}
			return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
				"node %s has incomplete cpuid_hash/host_kernel_release for JFS template %s",
				c.selectHost.ID(), logicalID)
		}
		// Rootfs-only cold boot does not restore guest memory, so any READY
		// variant of the template shares the same rootfs image.
		resolved, err := jfsTemplateVariantResolver(c.ctx, logicalID, "")
		if err != nil || strings.TrimSpace(resolved) == "" {
			return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
				"JFS template %s has no ready variant for rootfs-only boot on node %s: %v",
				logicalID, c.selectHost.ID(), err)
		}
		annotations[constants.CubeAnnotationJFSTemplateVariantID] = strings.TrimSpace(resolved)
		return nil
	}
	resolved, err := jfsTemplateVariantResolver(c.ctx, logicalID, variantID)
	if err != nil {
		if rootfsOnly {
			resolved, err = jfsTemplateVariantResolver(c.ctx, logicalID, "")
			if err == nil && strings.TrimSpace(resolved) != "" {
				annotations[constants.CubeAnnotationJFSTemplateVariantID] = strings.TrimSpace(resolved)
				return nil
			}
		}
		return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
			"JFS template %s has no ready variant for node %s: %v",
			logicalID, c.selectHost.ID(), err)
	}
	if strings.TrimSpace(resolved) != variantID {
		return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
			"JFS template %s variant mapping mismatch for node %s",
			logicalID, c.selectHost.ID())
	}
	annotations[constants.CubeAnnotationJFSTemplateVariantID] = variantID
	return nil
}

// bindTemplateReplicaComponentVersions injects component versions from the
// scheduled node's ready replica (or resolved JFS/Cubestor variant), keeping
// operator pins intact and resetting prior-node values across reschedules.
func (c *createSandboxContext) bindTemplateReplicaComponentVersions() {
	if c == nil || c.cubeletReq == nil || c.selectHost == nil || templateReplicaComponentResolver == nil {
		return
	}
	annotations := c.cubeletReq.GetAnnotations()
	templateID := strings.TrimSpace(annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	if templateID == "" || strings.TrimSpace(annotations[constants.CubeAnnotationRuntimeSnapshotID]) != "" {
		return
	}
	c.resetComponentVersionAnnotations(annotations)

	variantID := strings.TrimSpace(annotations[constants.CubeAnnotationJFSTemplateVariantID])
	allowAnyReady := variantID == "" && constants.IsSharedRemoteBackend(annotations[constants.CubeAnnotationStorageBackend])
	versions, ok, err := templateReplicaComponentResolver(c.ctx, templateID, c.selectHost.ID(), variantID, allowAnyReady)
	if err != nil {
		log.G(c.ctx).Warnf("resolve template replica component versions failed template=%s host=%s variant=%s: %v",
			templateID, c.selectHost.ID(), variantID, err)
		return
	}
	if ok {
		applyReplicaComponentVersions(annotations, versions)
	}
}

func (c *createSandboxContext) resetComponentVersionAnnotations(annotations map[string]string) {
	if c.baseComponentVersions == nil {
		c.baseComponentVersions = make(map[string]string, len(replicaComponentVersionKeys))
		for _, k := range replicaComponentVersionKeys {
			if v := strings.TrimSpace(annotations[k]); v != "" {
				c.baseComponentVersions[k] = v
			}
		}
		return
	}
	for _, k := range replicaComponentVersionKeys {
		if v, pinned := c.baseComponentVersions[k]; pinned {
			annotations[k] = v
		} else {
			delete(annotations, k)
		}
	}
}

func applyReplicaComponentVersions(annotations map[string]string, versions ReplicaComponentVersions) {
	for _, kv := range [4]struct{ key, val string }{
		{constants.CubeAnnotationComponentCubeImageVersion, versions.GuestImage},
		{constants.CubeAnnotationComponentCubeAgentVersion, versions.Agent},
		{constants.CubeAnnotationComponentCubeKernelVersion, versions.Kernel},
		{constants.CubeAnnotationComponentCubeShimVersion, versions.Shim},
	} {
		if v := strings.TrimSpace(kv.val); v != "" && strings.TrimSpace(annotations[kv.key]) == "" {
			annotations[kv.key] = v
		}
	}
}

func (c *createSandboxContext) refreshAndAdmitHost() error {
	current, err := admitSelectedHost(c.selectHost, localcache.GetNode)
	if err != nil {
		return err
	}
	c.selectHost = current
	return nil
}

// admitSelectedHost re-reads the selected host from cache and rejects cordoned
// nodes. getNode is injected so unit tests cover all admission paths without a
// live localcache.
func admitSelectedHost(selected *node.Node, getNode func(string) (*node.Node, bool)) (*node.Node, error) {
	if selected == nil {
		return nil, ret.Err(errorcode.ErrorCode_SelectNodesFailed, "no selected host")
	}
	current, ok := getNode(selected.ID())
	if !ok {
		return nil, ret.Errorf(errorcode.ErrorCode_SelectNodesFailed, "selected host missing from cache: %s", selected.ID())
	}
	if !current.SchedulingAllowed() {
		return nil, ret.Errorf(errorcode.ErrorCode_SelectNodesFailed,
			"node %s is scheduling-disabled (cordon); new sandboxes are not admitted", current.ID())
	}
	return current, nil
}

// abortUndispatchedCreate and beginCreateDispatch race on the same state. Once
// an RPC may have reached a node, subsequent retries cannot make its result known.
func (c *createSandboxContext) abortUndispatchedCreate() bool {
	c.dispatchState.CompareAndSwap(createDispatchPending, createDispatchAborted)
	return c.dispatchState.Load() == createDispatchAborted
}

func (c *createSandboxContext) beginCreateDispatch() bool {
	c.dispatchState.CompareAndSwap(createDispatchPending, createDispatchStarted)
	return c.dispatchState.Load() == createDispatchStarted
}

func (c *createSandboxContext) callCubelet() bool {
	operation := createoperation.FromContext(c.ctx)
	if operation == nil && !c.beginCreateDispatch() {
		return false
	}

	localcache.IncrNodeConcurrent(c.selectHost)
	defer func() {
		if r := recover(); r != nil {
			log.G(c.ctx).Fatalf("Handle panic:%+v", string(debug.Stack()))
			c.setMasterRsp(int(errorcode.ErrorCode_ReqCubeAPIFailed), "panic fatal error")
		}
		localcache.DecrNodeConcurrent(c.selectHost)
		c.cubeletEndTime = time.Now()
	}()

	// Rebuild creates reuse the sandbox id; record the selected node even when
	// the create fails so a retry can tell its own instance apart.
	if c.masterRsp != nil && c.selectHost != nil &&
		strings.TrimSpace(c.cubeletReq.GetAnnotations()[constants.CubeAnnotationDesiredSandboxID]) != "" {
		c.masterRsp.HostID = c.selectHost.ID()
		c.masterRsp.HostIP = c.selectHost.HostIP()
	}
	calleeEndpoint := cubelet.GetCubeletAddr(c.selectHost.HostIP())
	rpcCtx, rpcSpan := telemetry.Start(c.ctx, telemetry.SpanCreateCubelet,
		trace.WithAttributes(
			attribute.Int(telemetry.AttrAttempt, int(c.retryTimes)+1),
			attribute.String(telemetry.AttrNodeID, c.selectHost.ID()),
		))
	c.cubeletStartTime = time.Now()
	var beforeDispatch func() error
	if operation != nil {
		beforeDispatch = func() error {
			if err := rpcCtx.Err(); err != nil {
				return err
			}
			if err := operation.Dispatch(rpcCtx, c.selectHost.ID(), c.selectHost.HostIP()); err != nil {
				log.G(rpcCtx).Warnf("record sandbox create dispatch: %v", err)
				return ret.Err(createoperation.Unavailable, "idempotent create dispatch unavailable")
			}
			// A timeout can seal this worker while the SQL update is in
			// flight. In that case the committed record stays ambiguous
			// and the sealed worker still cannot send a Create RPC.
			if !c.beginCreateDispatch() {
				return context.Canceled
			}
			return nil
		}
	}
	result, err := createWithDispatchGuard(rpcCtx, calleeEndpoint, c.cubeletReq, nil, beforeDispatch)
	c.cubeletRsp, c.volumeGuarded = result.rsp, result.guarded
	reportFailed := volumeCreateReportFailed(c.cubeletRsp)
	if result.createdSandboxID != "" && (err != nil || reportFailed) {
		c.failoverTask = c.newCreateFailoverTask(calleeEndpoint, result.createdSandboxID)
	}
	if operation != nil {
		switch {
		case err != nil:
			telemetry.End(rpcSpan, err)
			status, _ := ret.FromError(err)
			c.setMasterRsp(int(status.Code()), status.Message())
			c.cubeletRsp = nil
			return false
		case c.cubeletRsp.GetRet() == nil ||
			(c.cubeletRsp.GetRet().GetRetCode() == cubeleterrorcode.ErrorCode_Success &&
				c.cubeletRsp.GetSandboxID() != operation.SandboxID()) ||
			!matchesCreateResponse(c.cubeletReq, c.cubeletRsp):
			telemetry.EndWithCode(rpcSpan, createoperation.Unknown)
			c.setMasterRsp(createoperation.Unknown, "missing or mismatched sandbox create response")
			c.cubeletRsp = nil
			return false
		}
		telemetry.EndWithCode(rpcSpan, int(c.cubeletRsp.GetRet().GetRetCode()))
		// No scheduler retry is permitted after a keyed RPC. Even a node
		// application error does not generally certify that no VM started.
		return false
	}
	if reportFailed || (c.volumeGuarded && !result.failureSettled &&
		(err != nil || c.cubeletRsp.GetRet() == nil || c.cubeletRsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success)) {
		c.volumeAdmissionFailed = true
		switch {
		case err != nil:
			telemetry.End(rpcSpan, err)
			if status, ok := ret.FromError(err); ok {
				c.setMasterRsp(int(status.Code()), status.Message())
			} else {
				c.setMasterRsp(int(errorcode.ErrorCode_ReqCubeAPIFailed), "plugin volume Create outcome unknown")
			}
		case c.cubeletRsp.GetRet() == nil:
			telemetry.EndWithCode(rpcSpan, int(errorcode.ErrorCode_Unknown))
			c.setMasterRsp(int(errorcode.ErrorCode_Unknown), "missing plugin volume Create result")
		default:
			status := c.cubeletRsp.GetRet()
			telemetry.EndWithCode(rpcSpan, int(status.GetRetCode()))
			c.setMasterRsp(int(status.GetRetCode()), status.GetRetMsg())
		}
		return false
	}
	if err != nil {
		telemetry.End(rpcSpan, err)
		return c.errRetry(err)
	}
	telemetry.EndWithCode(rpcSpan, int(c.cubeletRsp.GetRet().GetRetCode()))
	retry := c.errorCodeRetry()
	if result.failureSettled && !retry {
		status := c.cubeletRsp.GetRet()
		c.setMasterRsp(int(status.GetRetCode()), status.GetRetMsg())
	}
	return retry
}

func (c *createSandboxContext) dealSuccResult() {
	if c.cubeletRsp.GetRet().GetRetCode() == cubeleterrorcode.ErrorCode_Success {
		c.masterRsp.SandboxID = c.cubeletRsp.GetSandboxID()
		c.masterRsp.SandboxIP = c.cubeletRsp.GetSandboxIP()
		c.masterRsp.HostIP = c.selectHost.HostIP()
		c.masterRsp.HostID = c.selectHost.ID()
		if c.cubeletRsp.GetExtInfo() != nil {
			if v, ok := c.cubeletRsp.GetExtInfo()[constants.CubeExtQueueKey]; ok {
				c.masterRsp.ExtInfo[constants.CubeExtQueueKey] = string(v)
			}
			if v, ok := c.cubeletRsp.GetExtInfo()[constants.CubeExtNumaKey]; ok {
				c.masterRsp.ExtInfo[constants.CubeExtNumaKey] = string(v)
			}
		}
		// Apply any node-level volume ref-count transitions (0→1) reported by
		// Cubelet so the volume DB knows how many nodes reference each volume.
		if !c.volumeGuarded {
			volrefcount.ApplyFromExtInfo(c.ctx, c.cubeletRsp.GetExtInfo())
		}
		if config.GetConfig().CubeletConf.EnableExposedPort {
			if c.cubeletRsp.GetPortMappings() != nil {
				c.cubeletRspPorts = make(map[string]string)
				for _, m := range c.cubeletRsp.GetPortMappings() {
					c.cubeletRspPorts[strconv.FormatInt(int64(m.GetContainerPort()), 10)] = strconv.FormatInt(int64(m.GetHostPort()), 10)
				}
			}
			if len(c.cubeletRspPorts) == 0 {
				log.G(c.ctx).Warnf("no port mapping in response")
			}
		}
		// A successful create requires both the route and the idle policy.
		g := new(errgroup.Group)
		g.Go(func() error {
			redisStart := time.Now()
			_, span := telemetry.Start(c.ctx, telemetry.SpanCreateRedis)
			redisErr := c.setProxyToRedis()
			telemetry.End(span, redisErr)
			c.redisCost = time.Since(redisStart)
			return redisErr
		})
		g.Go(func() error {
			specStart := time.Now()
			_, span := telemetry.Start(c.ctx, telemetry.SpanCreateSpec)
			defer span.End()
			err := c.persistSandboxSpec()
			c.specCost = time.Since(specStart)
			return err
		})
		if err := g.Wait(); err != nil {
			c.setMasterRsp(int(errorcode.ErrorCode_DBError), fmt.Sprintf("persist sandbox metadata: %v", err))
			return
		}
		if IsEvacuationReplay(c.ctx) && c.masterRsp != nil && c.selectHost != nil {
			syncNodeIdleTimerFromStore(c.ctx, c.masterRsp.SandboxID, c.selectHost.ID(), c.selectHost.IP, c.cubeletReq.GetInstanceType())
		}

		c.setMasterRsp(int(c.cubeletRsp.GetRet().GetRetCode()), c.cubeletRsp.GetRet().GetRetMsg())
	}
}

// persistSandboxSpec keeps spec hooks best-effort. Only an uncommitted node
// policy fails creation: other recovery paths tolerate a missing stored spec.
func (c *createSandboxContext) persistSandboxSpec() error {
	originReq := createOriginRequestFromContext(c.ctx)
	if originReq == nil || c.masterRsp == nil || c.masterRsp.SandboxID == "" || c.selectHost == nil {
		return fmt.Errorf("missing sandbox create identity or spec")
	}
	sandboxID := c.masterRsp.SandboxID
	if getTimeoutProvider() == nil {
		return fmt.Errorf("idle policy store unavailable")
	}
	hookCtx := c.ctx
	if c.cubeletReq != nil {
		hookCtx = withPresetPolicyID(hookCtx, c.cubeletReq.GetAnnotations()[idleAnnoPolicyID])
	}
	if err := runAfterCreateSandboxSuccessHook(hookCtx, sandboxID, c.selectHost.ID(), c.selectHost.HostIP(), originReq); err != nil {
		log.G(c.ctx).Warnf("post-create hook failed sandbox=%s: %v", sandboxID, err)
		if errors.Is(err, ErrIdlePolicyWrite) {
			return err
		}
	}
	return nil
}

func (c *createSandboxContext) newCreateFailoverTask(endpoint, sandboxID string) *task.Task {
	return &task.Task{
		BaseInfo: task.BaseInfo{
			InstanceType: c.cubeletReq.GetInstanceType(),
			SandboxID:    sandboxID,
		},
		RequestId: c.masterRsp.RequestID,
		Request: &cubebox.DestroyCubeSandboxRequest{
			RequestID: c.cubeletReq.GetRequestID(),
			SandboxID: sandboxID,
			Filter: &cubebox.CubeSandboxFilter{
				InstanceType: c.cubeletReq.GetInstanceType(),
			},
		},
		TaskType:               task.DestroySandbox,
		CallEp:                 endpoint,
		NodeID:                 c.selectHost.ID(),
		CreateFailover:         true,
		EvacuationFailover:     IsEvacuationReplay(c.ctx),
		EvacuationSourceNodeID: c.evacuationSourceNodeID,
		EvacuationPendingProxy: c.pendingEvacuationProxy,
	}
}

func (c *createSandboxContext) failover() {
	if c.masterRsp.Ret.RetCode == int(errorcode.ErrorCode_Success) {
		return
	}
	t := c.failoverTask
	if t == nil {
		sandboxID := c.masterRsp.SandboxID
		if sandboxID == "" || sandboxID != c.cubeletRsp.GetSandboxID() ||
			c.cubeletRsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success ||
			!matchesCreateResponse(c.cubeletReq, c.cubeletRsp) {
			return
		}
		t = c.newCreateFailoverTask(cubelet.GetCubeletAddr(c.selectHost.HostIP()), sandboxID)
	}

	rt := CubeLog.GetTraceInfo(c.ctx).DeepCopy()
	rt.Action = string(task.DestroySandbox)
	rt.CalleeAction = string(task.DestroySandbox)
	rt.CalleeEndpoint = t.CallEp
	t.Ctx = CubeLog.WithRequestTrace(context.WithoutCancel(c.ctx), rt)
	if lifecyclePublisher.Enabled() {
		t.Ctx = webhook.WithOrigin(t.Ctx, webhook.OriginCreateFailover)
	}
	if err := task.AddAsyncTask(t); err != nil {
		log.G(c.ctx).Fatalf("failover_DestroySandbox error:%+v", err.Error())
	}
}

func (c *createSandboxContext) errRetry(err error) (retry bool) {
	if err == nil {
		return false
	}

	defer func() {
		c.backoffRetryDelay()
	}()
	c.cubeletRsp = &cubebox.RunCubeSandboxResponse{
		Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode(errorcode.ErrorCode_ReqCubeAPIFailed),
			RetMsg:  err.Error(),
		},
	}
	c.reschedule = true
	log.G(c.ctx).Errorf("retries:%d,reschedule:%v,LoopRetry:%v,host:%s,errRetry:%v", c.retryTimes, c.reschedule,
		c.loopRetry, c.selectHost.HostIP(), err)
	return true
}

func (c *createSandboxContext) errorCodeRetry() (retry bool) {
	if c.cubeletRsp.GetRet().GetRetCode() == cubeleterrorcode.ErrorCode_Success {
		return false
	}
	defer func() {
		if retry {
			log.G(c.ctx).Errorf("retries:%d,reschedule:%v,LoopRetry:%v,errorCodeRetry:%v,host:%s", c.retryTimes,
				c.reschedule, c.loopRetry, utils.InterfaceToString(c.cubeletRsp), c.selectHost.HostIP())
			if errorcode.IsBackoffRetryCode(errorcode.MasterCode(c.cubeletRsp.GetRet().GetRetCode())) {

				c.backoffRetryDelay()
			}
		}
	}()

	if c.cubeletRsp.GetRet().GetRetCode() == cubeleterrorcode.ErrorCode_HostResourcesNotEnough {
		c.loopRetry = false
		c.reschedule = !c.directHost
		if c.reschedule && c.retryTimes < l.CreateRetryConf.MaxRetry() {
			c.selctx.AddLastBadNode(c.selectHost)
			return true
		}
		c.setMasterRsp(int(errorcode.ErrorCode_SelectNodesNoRes), c.cubeletRsp.GetRet().GetRetMsg())
		return false
	}

	if errorcode.IsExcludesRetryCode(errorcode.MasterCode(c.cubeletRsp.GetRet().GetRetCode())) {
		c.loopRetry = false
		c.reschedule = false
		return false
	}

	if errorcode.IsReuseCode(errorcode.MasterCode(c.cubeletRsp.GetRet().GetRetCode())) {
		c.loopRetry = false
		c.reschedule = false
		if c.retryTimes <= l.CreateRetryConf.MaxRetry() {
			return true
		}
	}

	if errorcode.IsLoopRetryCode(errorcode.MasterCode(c.cubeletRsp.GetRet().GetRetCode())) {
		c.loopRetry = true
		c.reschedule = true
		if c.retryTimes <= l.CreateRetryConf.LoopMaxRetry() {
			return true
		}
	}
	return false
}

func (c *createSandboxContext) schedule() (err error) {
	if c.directHost || !c.reschedule {

		return nil
	}

	_, span := telemetry.Start(c.ctx, telemetry.SpanCreateSchedule)
	defer func() {
		telemetry.End(span, err)
	}()

	c.selectHost, err = scheduler.Select(c.selctx)
	if err != nil {
		return err
	}
	if c.selectHost == nil {
		return ret.Err(errorcode.ErrorCode_SelectNodesNoRes, scheduler.ErrNoRes.Error())
	}
	return nil
}

func (c *createSandboxContext) backoffRetryDelay() {
	if c.delay == 0 {
		c.delay = config.GetConfig().CubeletConf.BackoffRetryDelay
	} else {
		maxDelay := time.Duration(config.GetConfig().CubeletConf.MaxDelayInSecond) * time.Second
		c.delay = time.Duration(float64(c.delay) * (1 + 0.8*rand.Float64()))
		if c.delay > maxDelay {
			c.delay = maxDelay
		}
	}

	if c.delay > 0 {
		_, span := telemetry.Start(c.ctx, telemetry.SpanCreateBackoff,
			trace.WithAttributes(attribute.Int64(telemetry.AttrWaitMS, c.delay.Milliseconds())))
		time.Sleep(c.delay)
		span.End()
	}
}

func (c *createSandboxContext) dealMetric() {
	if c == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.G(c.ctx).Fatalf("dealMetric:%+v", string(debug.Stack()))
		}
	}()

	baseRt := CubeLog.GetTraceInfo(c.ctx).DeepCopy()
	baseRt.Callee = constants.CubeLet
	baseRt.InstanceID = c.masterRsp.SandboxID
	baseRt.Action = "Create"
	baseRt.InstanceType = c.cubeletReq.GetInstanceType()

	if c.selectHost != nil {
		baseRt.CalleeEndpoint = cubelet.GetCubeletAddr(c.selectHost.HostIP())
		baseRt.CalleeCluster = c.selectHost.ClusterLabel
	}
	baseRt.RetCode = int64(c.masterRsp.Ret.RetCode)
	baseRt.ErrorCode = CubeLog.CodeSuccess

	cost := c.endTime.Sub(c.startTime)
	baseRt.CalleeAction = constants.ExtInfoCubeE2E
	baseRt.Cost = cost
	CubeLog.Trace(baseRt)

	baseRt.CalleeAction = constants.CubeMasterInnerId
	baseRt.Cost = cost - c.cubeletEndTime.Sub(c.cubeletStartTime)
	CubeLog.Trace(baseRt)

	if c.retryCost > 5*time.Millisecond {
		baseRt.CalleeAction = constants.CubeMasterInnerRetryID
		baseRt.Cost = c.retryCost
		CubeLog.Trace(baseRt)
	}

	baseRt.CalleeAction = constants.CubeMasterInnerHandleID
	baseRt.Cost = c.endTime.Sub(c.cubeletEndTime)
	CubeLog.Trace(baseRt)

	if c.redisCost > 0 {
		baseRt.CalleeAction = constants.CubeMasterPostRedisID
		baseRt.Cost = c.redisCost
		CubeLog.Trace(baseRt)
	}
	if c.specCost > 0 {
		baseRt.CalleeAction = constants.CubeMasterPostSpecID
		baseRt.Cost = c.specCost
		CubeLog.Trace(baseRt)
	}

	baseRt.Callee = constants.CubeMasterScheduleId
	baseRt.CalleeAction = constants.ActionBufferHandle
	baseRt.Cost = c.startHandleTime.Sub(c.startTime)
	CubeLog.Trace(baseRt)
}

// Hides the node-local capacity code from the client.
func clientVisibleCreateCode(code int) int {
	if code == int(cubeleterrorcode.ErrorCode_HostResourcesNotEnough) {
		return int(errorcode.ErrorCode_SelectNodesNoRes)
	}
	return code
}

func (c *createSandboxContext) setMasterRsp(code int, msg string) {
	c.setMasterRspOnce.Do(func() {
		c.hasSetRet = true
		c.masterRsp.Ret.RetCode = code
		c.masterRsp.Ret.RetMsg = msg
	})
}

// priorEvacuationRoute returns the pre-create route when evacuate supplied one.
func (c *createSandboxContext) priorEvacuationRoute(sandboxID string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState, string, error) {
	if prep, ok := evacuationPriorRouteFromContext(c.ctx); ok {
		return prep.route, prep.state, prep.sourceNodeID, nil
	}
	prev, state := readEvacuationProxyRouteFn(c.ctx, sandboxID)
	return prev, state, "", nil
}

func (c *createSandboxContext) setProxyToRedis() error {
	if c.hasSetRet &&
		c.masterRsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {

		return nil
	}
	switch c.cubeletReq.GetInstanceType() {
	case cubebox.InstanceType_cubebox.String():
		// allow_public_traffic defaults to true (publicly reachable) to keep
		// pre-feature behavior intact. Only an explicit false unlocks the
		// per-sandbox token flow.
		var network *types.CubeNetworkConfig
		origReq := createOriginRequestFromContext(c.ctx)
		if origReq != nil {
			network = origReq.CubeNetworkConfig
		}
		proxy := &proxytypes.SandboxProxyMap{
			HostID:             c.selectHost.ID(),
			HostIP:             c.selectHost.HostIP(),
			SandboxID:          c.masterRsp.SandboxID,
			SandboxIP:          c.masterRsp.SandboxIP,
			SandboxPort:        "8080",
			CreatedAt:          strconv.FormatInt(time.Now().UnixNano(), 10),
			AllowPublicTraffic: true,
		}
		if network != nil && network.AllowPublicTraffic != nil {
			proxy.AllowPublicTraffic = *network.AllowPublicTraffic
		}
		if network != nil && network.MaskRequestHost != nil {
			proxy.MaskRequestHost = *network.MaskRequestHost
		}
		evacuation := IsEvacuationReplay(c.ctx)
		if evacuation {
			prev, state, sourceNodeID, err := c.priorEvacuationRoute(proxy.SandboxID)
			if err != nil {
				return err
			}
			c.evacuationSourceNodeID = sourceNodeID
			switch state {
			case localcache.RouteReadFound:
				if prev == nil {
					return fmt.Errorf("read prior proxy route for sandbox %s: empty", proxy.SandboxID)
				}
				// Older specs can lack policy fields. Keep the live policy for
				// fields the stored request does not explicitly configure.
				if network == nil || network.AllowPublicTraffic == nil {
					proxy.AllowPublicTraffic = prev.AllowPublicTraffic
				}
				if network == nil || network.MaskRequestHost == nil {
					proxy.MaskRequestHost = prev.MaskRequestHost
				}
				if !proxy.AllowPublicTraffic {
					proxy.TrafficAccessToken = prev.TrafficAccessToken
				}
				if prev.CreatedAt != "" {
					proxy.CreatedAt = prev.CreatedAt
				}
			case localcache.RouteReadGone:
				// Confirmed absent. Use the defaults for a new route.
			default:
				// Both public and private routes have metadata to preserve.
				return fmt.Errorf("read prior proxy route for sandbox %s: inconclusive", proxy.SandboxID)
			}
		}
		if !proxy.AllowPublicTraffic && proxy.TrafficAccessToken == "" {
			sum := sha256.Sum256([]byte(uuid.NewString()))
			proxy.TrafficAccessToken = hex.EncodeToString(sum[:])
		}

		if config.GetConfig().CubeletConf.EnableExposedPort {
			proxy.ContainerToHostPorts = c.cubeletRspPorts
		}

		err := setSandboxProxyMapFn(c.ctx, proxy)
		// A rebuild reuses an ID peers may still route. Invalidate even on
		// error, since Redis may have applied the write before losing the reply.
		desiredID := strings.TrimSpace(c.cubeletReq.GetAnnotations()[constants.CubeAnnotationDesiredSandboxID])
		if evacuation || desiredID != "" {
			publishSandboxRouteInvalidateFn(c.ctx, proxy.SandboxID)
		}
		if err != nil {
			if evacuation {
				copied := *proxy
				c.pendingEvacuationProxy = &copied
			}
			return err
		}
		// Surface the token to the master response only after the proxy
		// metadata is durably in Redis — avoids the window where API
		// callers receive a token CubeProxy cannot yet validate.
		c.masterRsp.TrafficAccessToken = proxy.TrafficAccessToken
		return nil
	}
	return nil
}

func (c *createSandboxContext) newContext(ctx context.Context, req *types.CreateCubeSandboxReq) error {
	c.selctx = selctx.New(config.GetConfig().Scheduler.LeastSelectName)
	c.selctx.InstanceType = req.InstanceType
	c.selctx.RequestLabels = config.GetConfig().Scheduler.ControlledProfileLabels(req.Labels)

	c.constructAffanity(ctx, req)
	c.done = make(chan struct{})
	c.cubeletRsp = &cubebox.RunCubeSandboxResponse{
		Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode_Unknown,
		},
	}

	cubeletReq, err := ConstructCubeletReq(ctx, req)
	if err != nil {
		return err
	}
	c.cubeletReq = cubeletReq

	reqResource, err := checkAndGetReqResource(req)
	if err != nil {
		return err
	}
	c.selctx.ReqRes = reqResource

	// Create RPC deadline uses create_timeout_insec, not idle TTL.
	createDeadline := time.Duration(config.GetConfig().CubeletConf.CreateTimeoutInsec) * time.Second
	c.ctx, c.cancel = context.WithTimeout(ctx, createDeadline)
	c.selctx.Ctx = c.ctx

	switch {
	case req.InsId != "":
		if !isDebug(req.Annotations) {
			return ret.Errorf(errorcode.ErrorCode_MasterParamsError, "invalid debug req:%s", req.InsId)
		}
		tmpResult, exist := localcache.GetNode(req.InsId)
		if !exist {
			return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed, "no such insId:%s", req.InsId)
		}
		c.selectHost = tmpResult
		c.directHost = true
	case req.InsIp != "":
		if !isDebug(req.Annotations) {
			return ret.Errorf(errorcode.ErrorCode_MasterParamsError, "invalid debug req:%s", req.InsIp)
		}
		tmpResult, exist := localcache.GetNodesByIp(req.InsIp)
		if !exist {
			return ret.Errorf(errorcode.ErrorCode_SelectNodesFailed, "no such InsIp:%s", req.InsIp)
		}
		c.selectHost = tmpResult
		c.directHost = true
	default:

	}
	return nil
}
func (c *createSandboxContext) constructAffanity(ctx context.Context, req *types.CreateCubeSandboxReq) {

	if v := constants.GetNodeSelector(ctx); v != nil {
		nl, ok := v.(affinity.NodeSelector)
		if ok {
			c.selctx.Affinity.NodeSelector = nl
		}
	}
	if v := constants.GetBackoffNodeSelector(ctx); v != nil {
		nl, ok := v.(affinity.NodeSelector)
		if ok {
			c.selctx.Affinity.BackoffNodeSelector = nl
		}
	}
	if v := constants.GetPreferredSchedulingTerms(ctx); v != nil {
		np, ok := v.(affinity.PreferredSchedulingTerms)
		if ok {
			c.selctx.Affinity.NodePrefererd = np
		}
	}
}

func (c *createSandboxContext) setProbeInfo() {
	if c.masterRsp.Ret.RetCode == int(errorcode.ErrorCode_Success) {
		if c.cubeletRsp != nil && c.cubeletRsp.GetExtInfo() != nil {
			if c.masterRsp.ExtInfo == nil {
				c.masterRsp.ExtInfo = make(map[string]string)
			}
			c.masterRsp.ExtInfo[constants.ExtInfoCubeE2E] = strconv.FormatInt(time.Since(c.startTime).Milliseconds(), 10)
			var probe int64
			for k, v := range c.cubeletRsp.GetExtInfo() {
				if strings.Contains(k, "-probe") {
					c.masterRsp.ExtInfo[k] = string(v)
					i, err := strconv.ParseInt(string(v), 10, 64)
					if err != nil {
						i = 0
					}
					probe += i
				}
			}
			c.masterRsp.ExtInfo["all-probe"] = strconv.FormatInt(probe, 10)
		}
	}
}

func isDebug(annotation map[string]string) bool {
	if annotation == nil {
		return false
	}
	v, ok := annotation[constants.AnnotationsDebug]
	if !ok {
		return false
	}
	return strings.ToLower(v) == "true"
}
