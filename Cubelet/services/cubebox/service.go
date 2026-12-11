// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	jsoniter "github.com/json-iterator/go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"k8s.io/utils/clock"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images/ext4image"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/runc"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubelet/resourcesource"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/createid"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

const (
	maxListCubebox = 5000
)

var _ cubebox.CubeboxMgrServer = &service{}

type ServicesConfig struct {
	CreateDeadlineStr string `toml:"create_dead_line"`
	createDeadline    time.Duration

	DestroyDeadlineStr string `toml:"destroy_dead_line"`
	destroyDeadline    time.Duration

	DeadContainerTTLStr string `toml:"dead_container_ttl"`
	deadContainerTTL    time.Duration

	// ShimIntentTTLStr bounds how long the "a shim may have been spawned"
	// record may keep a sandbox's tap, IP and volumes allocated when no
	// process can be found for it anywhere on the host. Every other piece of
	// evidence is consulted first, so this only ever decides a record that
	// names no live holder at all. "0"/"0s" disables the bound, which is the
	// fail-closed behaviour: such a sandbox then stays undeletable until an
	// operator clears it by hand.
	ShimIntentTTLStr string `toml:"shim_intent_ttl"`
	shimIntentTTL    time.Duration
}

var (
	defaultCreateDeadline   = 60 * time.Second
	defaultDestroyDeadline  = 60 * time.Second
	defaultDeadContainerTTL = 1 * time.Hour
	cleanerHeartBeat        = 10 * time.Second

	// defaultShimIntentTTL is deliberately far longer than a create can take
	// (defaultCreateDeadline): it only has to outlast a crash between writing
	// the spawn intent and recording the shim's pid, and it is the point at
	// which we stop believing such a record can still describe a live shim.
	defaultShimIntentTTL = 10 * time.Minute

	// createStuckThreshold bounds how long a sandbox may legitimately remain in
	// the CONTAINER_CREATED transient before DeadGC is allowed to probe it. The
	// create path saves the cubebox into the store (state CONTAINER_CREATED)
	// BEFORE runContainer binds the containerd task and sets StartedAt; within
	// that window RecoverContainer would find no task and wrongly stamp
	// Unknown=true. A real create completes (or fails and cleans up) well within
	// defaultCreateDeadline, so once CreatedAt is older than this the entry is
	// genuinely stuck and safe to reap. It MUST stay comfortably larger than
	// defaultCreateDeadline. Mirrors pausingStuckThreshold (update.go), which
	// bounds the PAUSING transient the same "2x the deadline" way.
	createStuckThreshold = 2 * defaultCreateDeadline
)

func defaultServiceConfig() *ServicesConfig {
	return &ServicesConfig{}
}

// parseShimIntentTTL reads the shim-intent TTL. It accepts the bare "0"
// spelling for "never age out" that time.ParseDuration rejects, and falls back
// to the default rather than silently disabling the bound on a typo: an
// unparsable value must not turn into the fail-closed setting by accident.
func parseShimIntentTTL(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultShimIntentTTL
	}
	if raw == "0" {
		return 0
	}
	t, err := time.ParseDuration(raw)
	switch {
	case err != nil || t < 0:
		CubeLog.Warnf("invalid shim_intent_ttl %q, using %s", raw, defaultShimIntentTTL)
		return defaultShimIntentTTL
	case t == 0:
		return 0 // "0s", "0m", ... all mean never age out
	default:
		return t
	}
}

func init() {
	registry.Register(&plugin.Registration{
		Type:   constants.CubeboxServicePlugin,
		ID:     constants.CubeboxServiceID.ID(),
		Config: defaultServiceConfig(),
		Requires: []plugin.Type{
			constants.InternalPlugin,
			constants.WorkflowPlugin,
			plugins.EventPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (_ interface{}, err error) {
			defer func() {
				if err != nil {
					CubeLog.Fatalf("plugin %s init fail:%v", constants.CubeboxServiceID, err.Error())
				}
			}()

			config := ic.Config.(*ServicesConfig)
			t, err := time.ParseDuration(config.CreateDeadlineStr)
			if err != nil || t == 0 {
				config.createDeadline = defaultCreateDeadline
			} else {
				config.createDeadline = t
			}

			t, err = time.ParseDuration(config.DestroyDeadlineStr)
			if err != nil || t == 0 {
				config.destroyDeadline = defaultDestroyDeadline
			} else {
				config.destroyDeadline = t
			}

			t, err = time.ParseDuration(config.DeadContainerTTLStr)
			if err != nil || t == 0 {
				config.deadContainerTTL = defaultDeadContainerTTL
			} else {
				config.deadContainerTTL = t
			}

			config.shimIntentTTL = parseShimIntentTTL(config.ShimIntentTTLStr)

			CubeLog.Infof("%v init config:%+v",
				fmt.Sprintf("%v.%v", constants.CubeboxServicePlugin, constants.CubeboxServiceID), config)

			ep, err := ic.GetByID(plugins.EventPlugin, "exchange")
			if err != nil {
				return nil, err
			}

			cp, err := ic.GetByID(constants.InternalPlugin, constants.CubeboxID.ID())
			if err != nil {
				return nil, err
			}
			cb, ok := cp.(*local)
			if !ok {
				return nil, fmt.Errorf("not a cubebox manager")
			}

			// The destroy path refuses to reclaim a sandbox while its spawn
			// intent is unresolved, and lives in the cubebox plugin; this
			// plugin owns the cleanup policy, so hand the bound across rather
			// than duplicating the configuration surface.
			cb.SetShimIntentTTL(config.shimIntentTTL)
			// Records written before Endpoint.ShimSpawnedAt existed have no age,
			// and an unresolvable age is the one thing the TTL cannot bound.
			// Stamp them now, before any cleanup can run, so they get a full
			// TTL instead of blocking forever.
			cb.BackfillShimIntentTimestamps(ic.Context)
			CubeLog.Infof("shim-spawn intent TTL is %s (0 means never age out)", config.shimIntentTTL)

			p, err := ic.GetByID(constants.WorkflowPlugin, constants.WorkflowID.ID())
			if err != nil {
				return nil, err
			}

			e, ok := p.(*workflow.Engine)
			if !ok {
				return nil, fmt.Errorf("not a workflow engine")
			}
			restarts := newRestartMgr(cb.cubeboxManger)
			s := &service{
				engine:                e,
				cubeboxMgr:            cb,
				cleaner:               newDeadContainerCleaner(config.deadContainerTTL),
				eventMonitor:          newEventMonitor(cb, restarts),
				restarts:              restarts,
				config:                config,
				events:                ep.(*exchange.Exchange),
				numaNodeIndex:         0,
				sandboxLifecycleLocks: utils.NewResourceLocks(),
				otherRuntime: &ociRuntime{
					cubeboxMgr: cb,
				},
			}

			s.rollbacks, err = newResumeRollbackCoordinator(ic.Context, s, rollbackJournalDir(s))
			if err != nil {
				return nil, fmt.Errorf("recover resume rollback tasks: %w", err)
			}

			// Publish the cubebox manager as the authoritative source of
			// allocated-resource metrics so the cubelet heartbeat loop can
			// pick it up without taking a hard dependency on this package.
			resourcesource.Set(cb)
			restarts.bind(s)
			restarts.Recover()
			go s.rollbacks.Run()
			restarts.startStatusReporter()
			restarts.startStabilizer()
			s.startIdleObserver(ic.Context)

			go func() {
				CubeLog.Info("Start subscribing containerd event")
				s.eventMonitor.subscribe(s.events)
				CubeLog.Info("Start event monitor")
				eventMonitorErrch := s.eventMonitor.start()

				eventMonitorErr := <-eventMonitorErrch

				s.eventMonitor.stop()

				if eventMonitorErr != nil {
					CubeLog.Errorf("Event monitor exit: %v", eventMonitorErr)
				}
			}()

			go s.destroyDeadContainers()

			return s, nil
		},
	})
}

type service struct {
	config       *ServicesConfig
	cubeboxMgr   *local
	cleaner      *deadContainerCleaner
	eventMonitor *eventMonitor
	engine       *workflow.Engine
	events       *exchange.Exchange
	cubebox.UnimplementedCubeboxMgrServer
	numaNodeIndex         uint32
	sandboxLifecycleLocks *utils.ResourceLocks
	rollbacks             *rollback.Coordinator
	restarts              *restartMgr
	idle                  *idleObserver

	otherRuntime *ociRuntime

	// Instance-scoped seam so Create-from-pause wiring can be exercised through
	// service.Create without an on-disk pause package. Nil uses the real loader.
	expandPauseSnapshotPackageFn func(*cubebox.RunCubeSandboxRequest) error
}

func (s *service) RegisterTCP(server *grpc.Server) error {
	cubebox.RegisterCubeboxMgrServer(server, s)
	return nil
}

func (s *service) Register(server *grpc.Server) error {
	cubebox.RegisterCubeboxMgrServer(server, s)
	return nil
}

func cloneRunReqForLog(req *cubebox.RunCubeSandboxRequest) *cubebox.RunCubeSandboxRequest {
	if req == nil {
		return nil
	}
	cloned, _ := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	return cloned
}

func redactRunReqForDebug(req *cubebox.RunCubeSandboxRequest) *cubebox.RunCubeSandboxRequest {
	tmpReq := cloneRunReqForLog(req)
	if tmpReq == nil {
		return nil
	}
	cubebox.RedactPluginVolumeAnnotations(tmpReq.Annotations)
	return tmpReq
}

func redactDestroyRequest(req *cubebox.DestroyCubeSandboxRequest) *cubebox.DestroyCubeSandboxRequest {
	if req == nil {
		return nil
	}
	cloned, _ := proto.Clone(req).(*cubebox.DestroyCubeSandboxRequest)
	if cloned == nil {
		return nil
	}
	cubebox.RedactPluginVolumeAnnotations(cloned.Annotations)
	return cloned
}

func safePrint(req *cubebox.RunCubeSandboxRequest) string {
	tmpReq := cloneRunReqForLog(req)
	if tmpReq == nil {
		return utils.InterfaceToString(req)
	}
	for _, c := range tmpReq.GetContainers() {
		c.Envs = []*cubebox.KeyValue{
			{
				Key:   "__BRIEF_SUMMARY__",
				Value: fmt.Sprintf("There are %d keys. Ignore the verbose envs here.", len(c.Envs)),
			},
		}
	}
	if tmpReq.Annotations != nil {
		tmpReq.Annotations[constants.MasterAnnotationsBlkQos] = "*"
		tmpReq.Annotations[constants.MasterAnnotationsNetWork] = "*"
		tmpReq.Annotations[constants.MasterAnnotationsFSQos] = "*"
		tmpReq.Annotations[constants.MasterAnnotationsUserData] = "*"
		cubebox.RedactPluginVolumeAnnotations(tmpReq.Annotations)
	}

	return utils.InterfaceToString(tmpReq)
}

func safePrintDebug(req *cubebox.RunCubeSandboxRequest) string {
	tmpReq := redactRunReqForDebug(req)
	if tmpReq == nil {
		return utils.InterfaceToString(req)
	}
	return utils.InterfaceToString(tmpReq)
}

// gatePausedReplace refuses to start a resume that would replace a PAUSED
// sandbox whose previous runtime may still be running.
//
// Everything the replacement does deletes the old sandbox's records, and that
// row is the only place its shim identity survives: once it is gone nothing on
// the host can match a still-running shim back to the sandbox, and the new
// attempt is handed a tap/IP that is still in use.
//
// The check runs here, before the create flow allocates network and volume:
// failing later would strand those allocations and, via failover, destroy the
// paused sandbox the user asked to resume.
func (s *service) gatePausedReplace(ctx context.Context, req *cubebox.RunCubeSandboxRequest) error {
	desired := strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
	if desired == "" {
		return nil
	}
	sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, desired)
	if err != nil || sb == nil || sb.SandboxID != desired {
		// No local record to replace: an ordinary create that happens to
		// carry the annotation.
		return nil
	}
	st := sb.GetStatus()
	if st == nil || st.Get().State() != cubebox.ContainerState_CONTAINER_PAUSED {
		// Only a fully PAUSED tombstone may be replaced. PAUSING still owns the
		// lifecycle lock and its cleanup, and a live sandbox must not be
		// touched; the create step rejects both as already exists.
		return nil
	}
	return s.cubeboxMgr.waitReplacedSandboxGone(ctx, sb)
}

func (s *service) Create(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.SpanCreate,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrInstanceType, req.GetInstanceType()),
			attribute.String(telemetry.AttrTemplateID,
				req.GetAnnotations()[constants.MasterAnnotationAppSnapshotTemplateID]),
		))
	rsp := &cubebox.RunCubeSandboxResponse{
		RequestID: req.RequestID,
		Ret:       &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
		ExtInfo:   map[string][]byte{},
	}
	var createInfo *workflow.CreateContext
	// Set when this node could not prepare the rootfs. The ret code is then
	// RootfsUnavailable, or NoSpaceLeftOnDevice when the disk filled up.
	rootfsUnavailable := false
	defer func() {
		if rootfsUnavailable && !ret.IsSuccessCode(rsp.GetRet().GetRetCode()) {
			rsp.ExtInfo[cubebox.ExtResumeRootfsUnavailable] = []byte("true")
		}
		if ret.IsSuccessCode(rsp.GetRet().GetRetCode()) || string(rsp.ExtInfo[cubebox.ExtVolumeCreateReportFailed]) == "true" {
			return
		}
		if createInfo != nil && createInfo.PluginVolumeRollback != nil {
			rsp.ExtInfo[cubebox.ExtVolumeCreateRolledBack] = []byte("true")
			if events := marshalVolumeRefEvents(createInfo.PluginVolumeRollback); events != nil {
				rsp.ExtInfo[constants.CubeExtVolumeRefEvents] = events
			}
		} else if (createInfo == nil || !createInfo.PluginVolumeAttachAttempted) && reportsPluginVolumeAttach(req) {
			rsp.ExtInfo[cubebox.ExtVolumeAttachNotStarted] = []byte("true")
		}
	}()
	// Registered first, so it runs after the defers below have filled rsp in.
	defer func() {
		span.SetAttributes(attribute.String(telemetry.AttrSandboxID, rsp.GetSandboxID()))
		telemetry.EndWithCode(span, int(rsp.GetRet().GetRetCode()))
	}()

	resumeID, idErr := resolveResumeSandboxID(req)
	if idErr != nil {
		status, _ := ret.FromError(idErr)
		rsp.Ret.RetCode = status.Code()
		rsp.Ret.RetMsg = status.Message()
		return rsp, nil
	}
	if resumeID != "" {
		// createid must allocate under the same canonical ID as the journal.
		req.Annotations[constants.MasterAnnotationDesiredSandboxID] = resumeID
		// Stamp resume attributes before the rollback gate or any other early failure.
		span.SetAttributes(
			attribute.String(telemetry.AttrAction, "resume"),
			attribute.String(telemetry.AttrSnapshotID,
				strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationPauseSnapshotID])),
		)
		if s.rejectIfResumeRollbackPending(rsp.Ret, resumeID) {
			return rsp, nil
		}
		lockCtx, lockSpan := telemetry.Start(ctx, telemetry.SpanCreateLock,
			trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, resumeID)))
		unlock, lockErr := s.sandboxLifecycleLocks.LockContext(lockCtx, resumeID)
		lockSpan.End()
		if lockErr != nil {
			if s.rejectIfResumeRollbackPending(rsp.Ret, resumeID) {
				return rsp, nil
			}
			rsp.Ret.RetMsg = "sandbox lifecycle operation is in progress; retry Resume after 2 seconds"
			rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
			return rsp, nil
		}
		defer unlock()
		if s.rejectIfResumeRollbackPending(rsp.Ret, resumeID) {
			return rsp, nil
		}
	}

	if b := strings.TrimSpace(req.GetBackend()); b != "" {
		if req.Annotations == nil {
			req.Annotations = map[string]string{}
		}
		if strings.TrimSpace(req.Annotations[constants.MasterAnnotationStorageBackend]) == "" {
			req.Annotations[constants.MasterAnnotationStorageBackend] = b
		}
	}
	// Pause Resume: Master sends a thin Create (ids only); expand containers /
	// volumes / annotations from sandbox_spec.json packed in the pause snap.
	expandPauseSnapshot := expandPauseSnapshotPackage
	if s.expandPauseSnapshotPackageFn != nil {
		expandPauseSnapshot = s.expandPauseSnapshotPackageFn
	}
	if err := expandPauseSnapshot(req); err != nil {
		rsp.Ret.RetMsg = err.Error()
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}
	pauseEnvdHash := takePauseEnvdInitHash(req)
	if err := checkParam(ctx, req); err != nil {
		rerr, _ := ret.FromError(err)
		rsp.Ret.RetMsg = rerr.Message()
		rsp.Ret.RetCode = rerr.Code()
		return rsp, nil
	}
	SetRunCubeSandboxRequestDefaultValue(req)
	if err := restartpolicy.Apply(req); err != nil {
		rsp.Ret.RetMsg = err.Error()
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}

	// Unknown mode values must fail rather than silently default to full.
	mode, modeErr := parseCommitSnapshotMode(req.GetSnapshotMode())
	if modeErr != nil {
		rsp.Ret.RetMsg = modeErr.Error()
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}

	start := time.Now()
	createInfo = &workflow.CreateContext{
		ReqInfo:           req,
		Failover:          true,
		SnapshotMode:      mode,
		PauseEnvdInitHash: pauseEnvdHash,
	}
	ctx = setDefaultContext(ctx, req, createInfo)

	ctx = context.WithValue(ctx, workflow.KCreateContext, createInfo)

	rt := &CubeLog.RequestTrace{
		Action:       "Create",
		RequestID:    req.RequestID,
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       s.engine.ID(),
		CalleeAction: "Create",
		FunctionType: createInfo.GetInstanceType(),
		InstanceType: createInfo.GetInstanceType(),
		AppID:        createInfo.GetAppID(),
		Qualifier:    getUserAgent(ctx),
	}
	ctx = CubeLog.WithRequestTrace(ctx, rt)
	if log.IsDebug() {
		log.G(ctx).Debugf("RunCubeSandboxRequest:%s", safePrintDebug(req))
	} else {
		log.G(ctx).Errorf("RunCubeSandboxRequest:%s", safePrint(req))
	}

	s.setRequestResource(createInfo, req)

	defer func() {
		cost := time.Since(start)
		if !ret.IsSuccessCode(rsp.Ret.RetCode) {
			log.G(ctx).WithFields(map[string]interface{}{
				"RetCode": int64(rsp.Ret.RetCode),
			}).Errorf("Create fail:%+v", rsp)
			workflow.RecordCreateMetric(ctx, ret.Err(rsp.Ret.RetCode, rsp.Ret.RetMsg), constants.CubeboxServiceID.ID(), cost)
		} else {
			workflow.RecordCreateMetric(ctx, nil, constants.CubeboxServiceID.ID(), cost)
		}
		dealCreateInnerMetric(rsp, createInfo)

		// The trace in ctx is shared with the asynchronous create failover,
		// which DeepCopy()s it once the flow fails. Never mutate that shared
		// object here: hand reportTrace its own copy instead.
		trace := CubeLog.GetTraceInfo(ctx).DeepCopy()
		trace.InstanceID = createInfo.SandboxID
		go s.reportTrace(trace, createInfo.GetMetric())
	}()

	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(ctx).Fatalf("Create panic info:%s, stack:%s", panicError, string(debug.Stack()))
		rsp.Ret.RetMsg = string(debug.Stack())
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	})

	defer func() {
		rsp.SandboxID = createInfo.SandboxID
		rsp.SandboxIP = getSandboxIp(createInfo)
		rsp.PortMappings = getAllocatedPort(createInfo)

	}()

	or, e := s.cubeboxMgr.getSandboxRuntime(req)
	if e != nil {
		log.G(ctx).Errorf("getSandboxRuntime fail:%s", e.Error())
		rsp.Ret.RetMsg = e.Error()
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}
	ctx = constants.WithRuntimeType(ctx, or.Type)
	ns := req.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	rt.Namespace = ns
	ctx = namespaces.WithNamespace(ctx, ns)
	// The gate has to run before the create flow allocates anything, and it
	// needs the same namespace the flow would have used to resolve the old
	// sandbox's shim.
	if err := s.gatePausedReplace(ctx, req); err != nil {
		rsp.Ret.RetMsg = fmt.Sprintf("cannot replace paused sandbox %s: %v",
			strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID]), err)
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		return rsp, nil
	}

	if constants.IsCubeRuntime(ctx) {
		if err := createid.Assign(createInfo); err != nil {
			rerr, _ := ret.FromError(err)
			rsp.Ret = &errorcode.Ret{RetCode: rerr.Code(), RetMsg: rerr.Message()}
			return rsp, nil
		}
		defer func() {
			if createInfo.ResumeCapacityRejected {
				rsp.ExtInfo[cubebox.ExtResumeCapacityRejected] = []byte("true")
			}
		}()
		release, rejected := s.cubeboxMgr.admitAndReserve(ctx, createInfo)
		if rejected != nil {
			rsp.Ret.RetMsg = rejected.RetMsg
			rsp.Ret.RetCode = rejected.RetCode
			return rsp, nil
		}
		defer release()
		if err := ensureRootfsBeforeVolumeAttach(ctx, req); err != nil {
			rerr, _ := ret.FromError(err)
			rsp.Ret.RetMsg = rerr.Message()
			rsp.Ret.RetCode = rerr.Code()
			rootfsUnavailable = ext4image.IsRootfsUnavailable(err)
			if noSpaceLeft(rsp.Ret.RetMsg) {
				rsp.Ret.RetCode = errorcode.ErrorCode_NoSpaceLeftOnDevice
			}
			return rsp, nil
		}
	}
	s.cubeboxMgr.armPausedTombstone(ctx, req, createInfo)
	ctx = workflow.WithCreateContext(ctx, createInfo)
	var createErr error
	// Services without a coordinator retain the original workflow failover.
	// Production initialization requires a coordinator before serving requests.
	if constants.IsCubeRuntime(ctx) && resumeID != "" && createInfo.Failover && s.rollbacks != nil {
		createInfo.RollbackTask, createErr = s.prepareResumeRollback(ctx, resumeID, req.RequestID)
		if createErr != nil {
			log.G(ctx).Errorf("prepare resume rollback %s: %v", resumeID, createErr)
			if status, ok := ret.FromError(createErr); ok && (status.Code() == errorcode.ErrorCode_PreConditionFailed || status.Code() == errorcode.ErrorCode_InvalidParamFormat) {
				rsp.Ret.RetCode = status.Code()
				rsp.Ret.RetMsg = status.Message()
			} else {
				rsp.Ret.RetCode = errorcode.ErrorCode_CreateStorageFailed
				rsp.Ret.RetMsg = "failed to persist resume rollback state"
			}
			return rsp, nil
		}
		defer s.activateUnfinishedResume(ctx, createInfo.RollbackTask)
	}
	armedID := ""
	if s.restarts != nil && restartpolicy.KeepsRequest(req.GetRestartPolicy()) && !createInfo.IsCreateSnapshot() {
		id := ""
		if req.GetAnnotations() != nil {
			id = strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
		}
		if id == "" && constants.IsCubeRuntime(ctx) {
			id = createInfo.SandboxID
			if req.Annotations == nil {
				req.Annotations = map[string]string{}
			}
			req.Annotations[constants.MasterAnnotationDesiredSandboxID] = id
		}
		if id != "" {
			createInfo.SandboxID = id
			s.restarts.armCreate(id, req)
			armedID = id
		}
	}
	if constants.IsCubeRuntime(ctx) {
		createErr = s.engine.Create(ctx, createInfo)
		createErr = s.finishResumeCreate(ctx, createInfo, createErr)
		if task := createInfo.RollbackTask; task != nil && s.rollbacks.Current(task) {
			// The deferred activation will hand this attempt to background cleanup.
			rsp.ExtInfo[cubebox.ExtResumeRollbackPending] = []byte("true")
		}
	} else {
		if createInfo.SandboxID == "" {
			createInfo.SandboxID = utils.GenerateID()
		}
		createErr = s.otherRuntime.Create(ctx, createInfo)
	}

	err, _ := ret.FromError(createErr)
	rsp.Ret.RetMsg = err.Message()
	rsp.Ret.RetCode = err.Code()
	// The images step wraps the coded rootfs error; surface the code so the
	// scheduler can try another node.
	rootfsUnavailable = ext4image.IsRootfsUnavailable(createErr)
	if rootfsUnavailable {
		rsp.Ret.RetCode = errorcode.ErrorCode_RootfsUnavailable
	}
	if ret.IsSuccessCode(rsp.GetRet().GetRetCode()) {
		if err := setCreateVolumeRefEvents(rsp, ns, createInfo); err != nil {
			log.G(ctx).Errorf("create volume reference report: %v", err)
			rsp.Ret.RetMsg = "could not confirm plugin volume reference report"
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.ExtInfo[cubebox.ExtVolumeCreateReportFailed] = []byte("true")
		}
	}
	// This also covers a rootfs download that filled the disk: Masters that
	// predate RootfsUnavailable already move NoSpaceLeftOnDevice to another
	// node, and ExtResumeRootfsUnavailable still marks it for the resume loop.
	if noSpaceLeft(rsp.Ret.RetMsg) {
		rsp.Ret.RetCode = errorcode.ErrorCode_NoSpaceLeftOnDevice
	}

	if strings.Contains(rsp.Ret.RetMsg, "because File name too long") {
		rsp.Ret.RetCode = errorcode.ErrorCode_SquashfsMountFailed
	}
	// Fallback restore when create failed without running failover (for example
	// on PreConditionFailed after local.Create removed the PAUSED row). Both
	// this path and failover's Destroy check PausedTombstoneGuard so neither can
	// overwrite a row owned by a newer attempt.
	if createInfo.RollbackTask == nil && !ret.IsSuccessCode(rsp.Ret.RetCode) && createInfo.PausedTombstone != nil {
		if err := s.cubeboxMgr.restorePausedTombstone(ctx, createInfo.PausedTombstone,
			createInfo.PausedTombstoneGuard); err != nil {
			log.G(ctx).Warnf("restore paused tombstone after failed resume: %v", err)
		}
	}
	if s.restarts != nil {
		if armedID != "" {
			s.restarts.finishCreate(armedID, ret.IsSuccessCode(rsp.Ret.RetCode))
		} else if ret.IsSuccessCode(rsp.Ret.RetCode) {
			s.restarts.Start(createInfo.SandboxID, req)
		}
	}
	if s.idle != nil && ret.IsSuccessCode(rsp.Ret.RetCode) && createInfo.SandboxID != "" {
		if sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, createInfo.SandboxID); err == nil && sb != nil {
			s.idle.ArmFromAnnotations(sb, req.GetAnnotations())
		}
	}
	return rsp, nil
}

func SetRunCubeSandboxRequestDefaultValue(req *cubebox.RunCubeSandboxRequest) {

	req.InstanceType = constants.GetInstanceTypeWithDefault(req.InstanceType)

	for i := range req.GetContainers() {
		if req.Containers[i].Image == nil {
			req.Containers[i].Image = &images.ImageSpec{
				StorageMedia: images.ImageStorageMediaType_docker.String(),
			}
			continue
		}
		if req.Containers[i].Image.StorageMedia == "" {
			req.Containers[i].Image.StorageMedia = images.ImageStorageMediaType_docker.String()
		}
	}

	if req.NetworkType == "" {
		req.NetworkType = cubebox.NetworkType_tap.String()
	}
}

func setCreateVolumeRefEvents(rsp *cubebox.RunCubeSandboxResponse, namespace string, createInfo *workflow.CreateContext) error {
	ids, err := volume.Global().TakeCreateReports(namespace, createInfo.SandboxID, createInfo.PluginVolumeIDs)
	if err != nil {
		return err
	}
	events := make([]workflow.VolumeRefEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, workflow.VolumeRefEvent{VolumeID: id, Referenced: 1})
	}
	if data := marshalVolumeRefEvents(events); data != nil {
		rsp.ExtInfo[constants.CubeExtVolumeRefEvents] = data
	}
	return nil
}

// setDestroyVolumeRefEvents reports node-level volume ref-count transitions
// (1→0) observed during destroy into the response ext_info. Only successful
// Detach calls populate VolumeRefEvents; plugin Detach failures roll back the
// local ref-count and do not emit events.
func setDestroyVolumeRefEvents(rsp *cubebox.DestroyCubeSandboxResponse, destroyInfo *workflow.DestroyContext) {
	if destroyInfo == nil {
		return
	}
	if data := marshalVolumeRefEvents(destroyInfo.VolumeRefEvents); data != nil {
		if rsp.ExtInfo == nil {
			rsp.ExtInfo = map[string][]byte{}
		}
		rsp.ExtInfo[constants.CubeExtVolumeRefEvents] = data
	}
}

// marshalVolumeRefEvents serialises volume ref-count transition events for the
// response ext_info. Returns nil when there is nothing to report.
func marshalVolumeRefEvents(events []workflow.VolumeRefEvent) []byte {
	if len(events) == 0 {
		return nil
	}
	data, err := jsoniter.Marshal(events)
	if err != nil {
		return nil
	}
	return data
}

func dealCreateInnerMetric(rsp *cubebox.RunCubeSandboxResponse, createInfo *workflow.CreateContext) {

	shimMetric := time.Duration(0)
	cubeboxMetric := time.Duration(0)
	probeMetric := time.Duration(0)
	serviceMetric := time.Duration(0)
	volumeMetric := time.Duration(0)
	for _, m := range createInfo.GetMetric() {
		if m != nil {
			rsp.ExtInfo[m.ID()] = []byte(strconv.FormatInt(m.Duration().Milliseconds(), 10))
			switch m.ID() {
			case constants.CubeboxID.ID():
				cubeboxMetric = m.Duration()
			case constants.CubeboxServiceID.ID():
				serviceMetric = m.Duration()
			case constants.ImagesID.ID(), constants.VolumeSourceID.ID():
				volumeMetric += m.Duration()
			default:
				if strings.HasPrefix(m.ID(), "sandbox") ||
					strings.HasPrefix(m.ID(), "container") {
					shimMetric += m.Duration()
				}
				if strings.Contains(m.ID(), constants.CubeProbeId) {
					probeMetric += m.Duration()
				}
			}
		}
	}
	service_inner := fmt.Sprintf("%s-inner", constants.CubeboxServiceID.ID())

	serviceInnermetric := serviceMetric - probeMetric - volumeMetric
	cuberInnerMetric := cubeboxMetric - shimMetric

	rsp.ExtInfo[constants.CubeInnerId] = []byte(strconv.FormatInt(cuberInnerMetric.Milliseconds(), 10))
	rsp.ExtInfo[service_inner] = []byte(strconv.FormatInt(serviceInnermetric.Milliseconds(), 10))
	er := ret.Err(rsp.Ret.RetCode, rsp.Ret.RetMsg)
	createInfo.AddMetric(er, constants.CubeInnerId, cuberInnerMetric)
	createInfo.AddMetric(er, service_inner, serviceInnermetric)
}

func getProbeDuration(req *cubebox.RunCubeSandboxRequest) time.Duration {
	t := time.Duration(0)
	for _, c := range req.Containers {
		if c.GetProbe() != nil {
			t += time.Duration(c.GetProbe().TimeoutMs) * time.Millisecond
			t += time.Duration(c.GetProbe().InitialDelayMs) * time.Millisecond
		}
	}
	return t
}

func (s *service) reportTrace(rt *CubeLog.RequestTrace, metrics []*workflow.Metric) {
	baseRt := rt.DeepCopy()
	for _, m := range metrics {
		if m != nil {
			err, _ := ret.FromError(m.Error())
			baseRt.Callee = m.ID()
			baseRt.Cost = m.Duration()
			baseRt.RetCode = int64(err.Code())
			baseRt.ErrorCode = CubeLog.CodeSuccess
			if m.Error() == nil && m.Duration() < 5*time.Millisecond {
				continue
			}
			CubeLog.Trace(baseRt)
		}
	}
}

func getSandboxIp(createInfo *workflow.CreateContext) string {
	if createInfo.NetworkInfo == nil {
		return ""
	}
	return createInfo.NetworkInfo.SandboxIP()
}

func getAppID(annotation map[string]string) int64 {
	return 0
}

func getUin(annotation map[string]string) string {
	return ""
}

func getSubUin(annotation map[string]string) string {
	return ""
}

func getAllocatedPort(createInfo *workflow.CreateContext) []*cubebox.PortMapping {
	if createInfo.NetworkInfo == nil {
		return nil
	}
	var res []*cubebox.PortMapping
	for _, p := range createInfo.NetworkInfo.AllocatedPorts() {
		res = append(res, &cubebox.PortMapping{
			ContainerPort: int32(p.ContainerPort),
			HostPort:      int32(p.HostPort),
		})
	}
	return res
}

func (s *service) Destroy(ctx context.Context, req *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
	ctx, span := telemetry.StartIfTraced(telemetry.ExtractGRPC(ctx), telemetry.SpanDelete,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, req.GetSandboxID())))
	if s.restarts != nil {
		s.restarts.Stop(req.GetSandboxID())
	}
	rsp := &cubebox.DestroyCubeSandboxResponse{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Ret:       &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
		ExtInfo:   map[string][]byte{},
	}
	defer func() { telemetry.EndWithCode(span, int(rsp.GetRet().GetRetCode())) }()
	start := time.Now()
	destroyInfo := &workflow.DestroyContext{
		DestroyInfo: req,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{
			SandboxID: req.SandboxID,
		},
	}
	ctx = context.WithValue(ctx, workflow.KDestroyContext, destroyInfo)
	ua := getUserAgent(ctx)

	rt := &CubeLog.RequestTrace{
		Action:       "Destroy",
		RequestID:    req.RequestID,
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       s.engine.ID(),
		CalleeAction: "Destroy",
		InstanceID:   req.SandboxID,
		FunctionType: destroyInfo.GetInstanceType(),
		InstanceType: destroyInfo.GetInstanceType(),
		AppID:        getAppID(req.Annotations),
		Qualifier:    ua,
	}
	ctx = CubeLog.WithRequestTrace(ctx, rt)
	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"cubeboxID": req.SandboxID,
		"step":      "cubeboxDestroy",
	})
	log.G(ctx).Errorf("DestroyCubeSandboxRequest:%+v", redactDestroyRequest(req))

	defer func() {
		if !ret.IsSuccessCode(rsp.Ret.RetCode) {
			stepLog.WithFields(map[string]interface{}{
				"RetCode": int64(rsp.Ret.RetCode),
			}).Errorf("Destroy fail:%+v", rsp)
			workflow.RecordDestroyMetric(ctx, ret.Err(rsp.Ret.RetCode, rsp.Ret.RetMsg),
				constants.CubeboxServiceID.ID(), time.Since(start))
		} else {
			workflow.RecordDestroyMetric(ctx, nil, constants.CubeboxServiceID.ID(), time.Since(start))
			stepLog.Infof("destroy cubebox success")
		}
		dealDestroyInnerMetric(rsp, destroyInfo)
		setDestroyVolumeRefEvents(rsp, destroyInfo)

		go s.reportTrace(CubeLog.GetTraceInfo(ctx), destroyInfo.GetMetric())
	}()

	defer recov.HandleCrash(func(panicError interface{}) {
		stepLog.Fatalf("Destroy panic info:%s, stack:%s", panicError, string(debug.Stack()))
		rsp.Ret.RetMsg = string(debug.Stack())
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	})

	if req.SandboxID == "" {
		rsp.Ret.RetMsg = "container name not found in DestroyCubeSandboxRequest"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}

	ns := namespaces.Default
	sb, getErr := s.cubeboxMgr.cubeboxManger.Get(ctx, req.SandboxID)
	if getErr == nil {
		if sb.ID != req.SandboxID && s.rejectIfResumeRollbackPending(rsp.Ret, sb.ID) {
			return rsp, nil
		}
		ns = sb.Namespace

		if sb.RequestSource != "" {
			ua := getUserAgent(ctx)
			stepLog = stepLog.WithFields(CubeLog.Fields{"user-agent": ua})
			if ua != sb.RequestSource {
				log.G(ctx).Warnf("Illegal deletion: user agent %q is not equal to the user agent in cubebox %q", ua, sb.RequestSource)
			}
		}
	}
	ctx = namespaces.WithNamespace(ctx, ns)

	if req.GetAnnotations() != nil {
		if set := req.GetAnnotations()["cube.debug.shim_create_fail"]; set == "true" {
			ctx = context.WithValue(ctx, "debug_create_fail", set)
		}
		if set := req.GetAnnotations()["cube.debug.destroy_forcibly"]; set == "true" {
			ctx = context.WithValue(ctx, "destroy_forcibly", set)
		}
		if set := req.GetAnnotations()[constants.AnnotationCollectMemOnExit]; set == "true" {
			ctx = constants.WithCollectMemory(ctx)
		}
		if set := req.GetAnnotations()["cube.debug.cleanup"]; set == "true" {
			if s.rejectIfResumeRollbackPending(rsp.Ret, req.SandboxID) {
				return rsp, nil
			}
			// Preserve the existing debug-cleanup contract: it marks the sandbox
			// before the early return and is not subject to the normal destroy
			// deadline or lifecycle lock.
			if getErr == nil && sb.UserMarkDeletedTime == nil {
				now := time.Now()
				sb.UserMarkDeletedTime = &now
				sb.DeleteRequestID = req.RequestID
				s.cubeboxMgr.cubeboxManger.SyncByID(ctx, req.SandboxID)
			}
			cleanOpts := &workflow.CleanContext{
				BaseWorkflowInfo: workflow.BaseWorkflowInfo{
					SandboxID: req.SandboxID,
				},
			}
			if err := s.engine.CleanUp(ctx, cleanOpts); err != nil {
				log.G(ctx).Fatalf("CleanUp:%s", err)
			}
			return rsp, nil
		}
	}

	ctx, cancel := context.WithTimeout(ctx, s.config.destroyDeadline)
	defer cancel()

	// Preserve the existing destroy path's fresh state read after its deadline
	// is established. Running deletes must not use the object observed before
	// annotation handling and timeout setup.
	destroyCtx := ctx
	sb, ctx, getErr = s.loadDestroySandboxRuntime(destroyCtx, req.SandboxID)
	ctx = log.WithLogger(ctx, stepLog)

	if (getErr == nil && constants.IsCubeRuntime(ctx)) || s.resumeRollbackPending(req.SandboxID) {
		if getErr == nil && !sandboxDeletable(sb, req.GetFilter()) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = "unmatched filter"
			return rsp, nil
		}
		if s.resumeRollbackPending(req.SandboxID) {
			// Join the shared cleanup without holding its lifecycle lock. This
			// also bypasses the slow retry interval for an explicit DELETE.
			if err := s.joinResumeRollback(ctx, req.SandboxID); err != nil {
				s.setResumeRollbackPending(rsp.Ret, req.SandboxID)
				return rsp, nil
			}
		}
		// Serialize Destroy with Pause/Resume. CoW Pause already exited the shim;
		// Destroy never wakes a paused sandbox (no resume-before-delete).
		lockDeadline, ok := deleteLifecycleLockDeadline(ctx, time.Now())
		if !ok {
			rsp.Ret.RetMsg = "cannot start delete: insufficient time remains for the Cubelet RPC response; retry DELETE after 5 seconds"
			rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
			return rsp, nil
		}
		lockCtx, lockCancel := context.WithDeadline(ctx, lockDeadline)
		defer lockCancel()
		unlock, lockErr := s.sandboxLifecycleLocks.LockContext(lockCtx, req.SandboxID)
		if lockErr != nil {
			rsp.Ret.RetMsg = "sandbox lifecycle operation is in progress; retry DELETE after 2 seconds"
			rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
			return rsp, nil
		}
		defer unlock()

		if s.rejectIfResumeRollbackPending(rsp.Ret, req.SandboxID) {
			return rsp, nil
		}
		sb, ctx, getErr = s.loadDestroySandboxRuntime(destroyCtx, req.SandboxID)
		ctx = log.WithLogger(ctx, stepLog)
	}

	if getErr == nil {
		// Marker-before-destroy for storage CDP hooks. Pause keep-tombstone
		// clears it after wipe so the PAUSED row is not treated as user-deleted.
		if sb.UserMarkDeletedTime == nil {
			now := time.Now()
			sb.UserMarkDeletedTime = &now
			sb.DeleteRequestID = req.RequestID
			s.cubeboxMgr.cubeboxManger.SyncByID(ctx, req.SandboxID)
		}

		if !constants.IsCubeRuntime(ctx) {
			destroyErr := s.otherRuntime.cubeboxMgr.Destroy(ctx, destroyInfo)
			if destroyErr != nil {
				rsp.Ret.RetMsg = destroyErr.Error()
				rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			} else {
				if s.idle != nil {
					s.idle.Disarm(sb)
				}
				rsp.Ret.RetMsg = "success"
				rsp.Ret.RetCode = errorcode.ErrorCode_Success
			}
			return rsp, nil
		}
	}

	// GC leftover / half-finished pause snaps on user Destroy. Never GC while
	// Pause keep-tombstone / tombstone delete still owns the pause snap.
	pauseSnapToGC := ""
	abortedPauseSnapToGC := ""
	restoreBaseToDetach := ""
	if getErr == nil {
		pauseSnapToGC = pauseSnapIDToGCOnDestroy(req, sb)
		if sb != nil && !isPauseKeepTombstone(req) && !isPauseDeleteTombstone(req) {
			abortedPauseSnapToGC = abortedPauseSnapshotID(sb)
			restoreBaseToDetach = sb.RestoreBaseID()
		}
	}

	// Final delete of a paused sandbox: only drop the PAUSED CubeBox store row.
	// Live runtime / volumes were already cleaned on Pause; snap GC is Master's job.
	if isPauseDeleteTombstone(req) {
		if getErr != nil {
			if errors.Is(getErr, utils.ErrorKeyNotFound) {
				s.cubeboxMgr.advancePausedTombstoneEpochIfTracked(req.SandboxID)
				rsp.Ret.RetCode = errorcode.ErrorCode_Success
				rsp.Ret.RetMsg = "success"
				return rsp, nil
			}
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = getErr.Error()
			return rsp, nil
		}
		var tombstoneSnapID, tombstoneBackend string
		if sb != nil {
			tombstoneSnapID = stampedPauseSnapshotID(sb)
			tombstoneBackend, _ = storageBackendFromAnnotations(req.GetAnnotations())
			if b := pauseCatalogBackend(sb); b != "" {
				tombstoneBackend = b
			}
		}
		_ = runc.Clean(ctx, req.SandboxID)
		if delErr := s.cubeboxMgr.cubeboxManger.Delete(ctx, &cubes.DeleteOption{CubeboxID: req.SandboxID}); delErr != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = delErr.Error()
			return rsp, nil
		}
		if s.idle != nil && sb != nil {
			s.idle.Disarm(sb)
		}
		s.cubeboxMgr.advancePausedTombstoneEpochIfTracked(req.SandboxID)
		if tombstoneSnapID != "" {
			s.detachPausedTombstoneMemoryAsync(ctx, tombstoneBackend, tombstoneSnapID, req.SandboxID)
		}
		rsp.Ret.RetCode = errorcode.ErrorCode_Success
		rsp.Ret.RetMsg = "success"
		return rsp, nil
	}

	err, _ := ret.FromError(s.engine.Destroy(ctx, destroyInfo))
	rsp.Ret.RetMsg = err.Message()
	rsp.Ret.RetCode = err.Code()
	if rsp.Ret.RetCode == errorcode.ErrorCode_Success && s.idle != nil && sb != nil {
		s.idle.Disarm(sb)
	}
	if rsp.Ret.RetCode == errorcode.ErrorCode_Success && isPauseKeepTombstone(req) {
		// Storage CDP required UserMarkDeletedTime during Destroy; clear it now so
		// the PAUSED CubeBox tombstone is not treated as user-deleted by GC/List.
		if sb2, get2 := s.cubeboxMgr.cubeboxManger.Get(ctx, req.SandboxID); get2 == nil && sb2 != nil {
			sb2.Lock()
			sb2.UserMarkDeletedTime = nil
			sb2.DeleteRequestID = ""
			sb2.Unlock()
			_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, req.SandboxID)
		}
	}
	if rsp.Ret.RetCode == errorcode.ErrorCode_Success && (pauseSnapToGC != "" || abortedPauseSnapToGC != "" || restoreBaseToDetach != "") {
		backend, _ := storageBackendFromAnnotations(req.GetAnnotations())
		if sb != nil {
			if b := pauseCatalogBackend(sb); b != "" {
				backend = b
			}
		}
		if pauseSnapToGC != "" {
			s.bestEffortCleanupPauseSnapshot(ctx, req.RequestID, pauseSnapToGC, cleanupBackendForPauseSnap(backend, pauseSnapToGC))
		}
		if abortedPauseSnapToGC != "" && abortedPauseSnapToGC != pauseSnapToGC {
			if s.bestEffortCleanupPauseSnapshot(ctx, req.RequestID, abortedPauseSnapToGC, cleanupBackendForPauseSnap(backend, abortedPauseSnapToGC)) {
				clearAbortedPauseSnapshotStamp(sb)
				_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, req.SandboxID)
			}
		}
		if restoreBaseToDetach != "" && restoreBaseToDetach != pauseSnapToGC {
			s.bestEffortDetachSnapshotMemory(ctx, backend, restoreBaseToDetach, req.SandboxID)
		}
	}
	return rsp, nil
}

func isPauseKeepTombstone(req *cubebox.DestroyCubeSandboxRequest) bool {
	if req == nil || req.GetAnnotations() == nil {
		return false
	}
	return req.GetAnnotations()[constants.AnnotationPauseKeepTombstone] == "true"
}

func isPauseDeleteTombstone(req *cubebox.DestroyCubeSandboxRequest) bool {
	if req == nil || req.GetAnnotations() == nil {
		return false
	}
	return req.GetAnnotations()[constants.AnnotationPauseDeleteTombstone] == "true"
}

func (s *service) loadDestroySandboxRuntime(ctx context.Context, sandboxID string) (*cubeboxstore.CubeBox, context.Context, error) {
	ns := namespaces.Default
	sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		return nil, namespaces.WithNamespace(ctx, ns), err
	}

	ctx = namespaces.WithNamespace(ctx, sb.Namespace)
	runtimeType := s.cubeboxMgr.config.DefaultRuntimeName
	if sb.OciRuntime != nil {
		runtimeType = sb.OciRuntime.Type
	}
	return sb, constants.WithRuntimeType(ctx, runtimeType), nil
}

func dealDestroyInnerMetric(rsp *cubebox.DestroyCubeSandboxResponse, destroyInfo *workflow.DestroyContext) {

	shimMetric := time.Duration(0)
	cubeboxMetric := time.Duration(0)
	prestopMetric := time.Duration(0)
	serviceMetric := time.Duration(0)
	for _, m := range destroyInfo.GetMetric() {
		if m != nil {
			rsp.ExtInfo[m.ID()] = []byte(strconv.FormatInt(m.Duration().Milliseconds(), 10))
			switch m.ID() {
			case constants.CubeboxID.ID():
				cubeboxMetric = m.Duration()
			case constants.CubeboxServiceID.ID():
				serviceMetric = m.Duration()
			default:
				if strings.HasPrefix(m.ID(), "sandbox") ||
					strings.HasPrefix(m.ID(), "container") {
					shimMetric += m.Duration()
				}
				if strings.Contains(m.ID(), constants.CubePrestopId) {
					prestopMetric += m.Duration()
				}
			}
		}
	}
	service_inner := fmt.Sprintf("%s-inner", constants.CubeboxServiceID.ID())
	serverInnerMetric := serviceMetric - prestopMetric
	rsp.ExtInfo[service_inner] = []byte(strconv.FormatInt(serverInnerMetric.Milliseconds(), 10))
	rsp.ExtInfo[constants.CubeInnerId] = []byte(strconv.FormatInt((cubeboxMetric - shimMetric).Milliseconds(),
		10))
	er := ret.Err(rsp.Ret.RetCode, rsp.Ret.RetMsg)
	destroyInfo.AddMetric(er, constants.CubeInnerId, cubeboxMetric-shimMetric)
	destroyInfo.AddMetric(er, service_inner, serverInnerMetric)
}

func setDefaultContext(ctx context.Context, req *cubebox.RunCubeSandboxRequest,
	createInfo *workflow.CreateContext) context.Context {
	if req.GetAnnotations() != nil {
		if set := req.GetAnnotations()["cube.debug.disable_failover"]; set == "true" {
			createInfo.Failover = false
		}
		if set := req.GetAnnotations()[constants.MasterAnnotationsDisableVmCgroup]; set == "true" {
			ctx = constants.WithDisableVMCgroup(ctx, true)
		}
		if set := req.GetAnnotations()[constants.MasterAnnotationsDisableHostCgroup]; set == "true" {
			ctx = constants.WithDisableHostCgroup(ctx, true)
		}
	}
	return ctx
}

func (s *service) List(ctx context.Context, req *cubebox.ListCubeSandboxRequest) (res *cubebox.ListCubeSandboxResponse, retErr error) {
	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(ctx).Fatalf("List panic info:%s, stack:%s", panicError, string(debug.Stack()))
		retErr = fmt.Errorf("internal error")
	})
	res = &cubebox.ListCubeSandboxResponse{}

	if req.GetId() != "" {
		items, err := s.filterGRPCContainer(nil, req)
		return &cubebox.ListCubeSandboxResponse{Items: items}, err
	}

	cubeboxInStore := s.cubeboxMgr.cubeboxManger.List()
	visible := cubeboxInStore[:0]
	for _, cb := range cubeboxInStore {
		if s.resumeCleanupPending(cb.ID) || (cb.SandboxID != cb.ID && s.resumeCleanupPending(cb.SandboxID)) {
			continue
		}
		visible = append(visible, cb)
	}
	cubeboxInStore = visible
	if len(cubeboxInStore) > maxListCubebox {
		sort.Slice(cubeboxInStore, func(i, j int) bool {
			left, right := cubeboxInStore[i], cubeboxInStore[j]
			if left.Status.IsTerminated() != right.Status.IsTerminated() {
				return !left.Status.IsTerminated()
			}
			if left.CreatedAt != right.CreatedAt {
				return left.CreatedAt > right.CreatedAt
			}
			return left.ID < right.ID
		})
		cubeboxInStore = cubeboxInStore[:maxListCubebox]
	}
	var cbs []*cubebox.CubeSandbox
	for _, cb := range cubeboxInStore {
		cbs = append(cbs, toGRPCCubeBox(cb, req.GetOption()))
	}

	cbs, err := s.filterGRPCContainer(cbs, req)

	return &cubebox.ListCubeSandboxResponse{Items: cbs}, err
}

func toGRPCContainer(c *cubeboxstore.Container) *cubebox.Container {
	status := cubeboxstore.Status{CreatedAt: c.CreatedAt}
	if c.Status != nil {
		status = c.Status.Get()
	}
	cc := &cubebox.Container{
		Id:         c.ID,
		Image:      c.Config.GetImage().GetImage(),
		Type:       constants.ContainerTypeContainer,
		Resources:  c.Config.GetResources(),
		State:      status.State(),
		CreatedAt:  c.CreatedAt,
		FinishedAt: status.FinishedAt,
		Labels:     maps.Clone(c.Labels),
	}

	switch cc.State {
	case cubebox.ContainerState_CONTAINER_PAUSING:
		cc.PausedAt = status.PausingAt
	case cubebox.ContainerState_CONTAINER_PAUSED:
		cc.PausedAt = status.PausedAt
	}

	if mounts := c.Config.GetVolumeMounts(); len(mounts) > 0 {
		cc.VolumeMounts = append(cc.VolumeMounts, mounts...)
	}

	if cc.Labels == nil {
		cc.Labels = make(map[string]string)
	}
	if c.IsPod {
		cc.Labels[constants.ContainerType] = constants.ContainerTypeSandBox
		cc.Type = constants.ContainerTypeSandBox
	} else {
		cc.Labels[constants.ContainerType] = constants.ContainerTypeContainer
	}
	cc.Labels[constants.ContainerName] = c.Name

	checkToImageSelfdefineType(cc, c.Config)

	return cc
}

func deepCopyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	n := make(map[string]string)
	for k, v := range m {
		n[k] = v
	}
	return n
}

func (s *service) filterGRPCContainer(sbs []*cubebox.CubeSandbox, req *cubebox.ListCubeSandboxRequest) ([]*cubebox.CubeSandbox, error) {
	if req == nil {
		return sbs, nil
	}

	if req.GetId() != "" {
		// An exact lookup must distinguish cleanup from absence, even after
		// the partial row is gone, so Master cannot resume on another node.
		if err := s.resumeCleanupListError(req.GetId()); err != nil {
			return nil, err
		}
		sb, err := s.cubeboxMgr.cubeboxManger.Get(context.Background(), req.GetId())
		if err != nil || sb == nil {
			// Cleanup may have started and removed the row during Get.
			return nil, s.resumeCleanupListError(req.GetId())
		}
		for _, id := range []string{sb.ID, sb.SandboxID} {
			if err := s.resumeCleanupListError(id); err != nil {
				return nil, err
			}
		}
		return []*cubebox.CubeSandbox{toGRPCCubeBox(sb, req.GetOption())}, nil
	}

	return applyCubeSandboxFilter(sbs, req.GetFilter()), nil
}

func applyCubeSandboxFilter(sbs []*cubebox.CubeSandbox, filter *cubebox.CubeSandboxFilter) []*cubebox.CubeSandbox {
	if filter == nil {
		return sbs
	}

	var filterd []*cubebox.CubeSandbox
	for _, sb := range sbs {
		var matchedContainer []*cubebox.Container
		for _, cntr := range sb.Containers {
			if filter.GetState() != nil && filter.GetState().GetState() != cntr.State {
				continue
			}
			if filter.GetLabelSelector() != nil {
				match := true
				for k, v := range filter.GetLabelSelector() {
					got, ok := cntr.Labels[k]
					if !ok || got != v {
						match = false
						break
					}
				}
				if !match {
					continue
				}
			}
			matchedContainer = append(matchedContainer, cntr)
		}

		if len(matchedContainer) == 0 {
			continue
		}

		sb.Containers = matchedContainer
		filterd = append(filterd, sb)
	}

	return filterd
}

func toGRPCCubeBox(box *cubeboxstore.CubeBox, opt *cubebox.ListCubeSandboxOption) *cubebox.CubeSandbox {
	cb := &cubebox.CubeSandbox{
		Id:           box.ID,
		Namespace:    box.Namespace,
		PortMappings: box.PortMappings,
		CreatedAt:    box.CreatedAt,
		Labels:       maps.Clone(box.Labels),
		NumaNode:     box.NumaNode,
	}
	if box.IP != "" && cb.Labels != nil && cb.Labels["cube.master.resume.request_id"] != "" {
		cb.Labels["cube.cubelet.sandbox_ip"] = box.IP
	}

	if status := box.MainStatus(); status != nil {
		stored := status.Get()
		cb.ErrorReason = stored.Reason
		switch stored.State() {
		case cubebox.ContainerState_CONTAINER_PAUSING:
			cb.PausedAt = stored.PausingAt
		case cubebox.ContainerState_CONTAINER_PAUSED:
			cb.PausedAt = stored.PausedAt
		}
	}

	// List is the inventory used to reconcile memory backing. Publish the
	// last restore, never the commit base or a label left by an older build.
	// Templates and pause packages have separate lifecycles.
	delete(cb.Labels, constants.MasterAnnotationRuntimeRestoreSnapshotID)
	delete(cb.Labels, constants.MasterAnnotationRuntimeRestoreSnapshotGen)
	if base := liveMemorySnapshot(box); base.SnapshotID != "" && base.SnapshotID != cb.Labels[constants.MasterAnnotationPauseSnapshotID] {
		if cb.Labels == nil {
			cb.Labels = make(map[string]string)
		}
		cb.Labels[constants.MasterAnnotationRuntimeRestoreSnapshotID] = base.SnapshotID
		if base.SandboxGen != 0 {
			cb.Labels[constants.MasterAnnotationRuntimeRestoreSnapshotGen] = strconv.FormatUint(uint64(base.SandboxGen), 10)
		}
	}

	for _, c := range box.AllContainers() {
		cc := toGRPCContainer(c)
		if c.IsPod {
			for key, v := range cb.Labels {
				cc.Labels[key] = v
			}
			if box.RestartState != "" || box.RestartCount > 0 || box.LastExitReason != "" {
				cc.RestartStats = &cubebox.RestartStats{
					RestartCount:            box.RestartCount,
					LastSuccessfulRestartAt: box.LastSuccessfulRestartAt,
					LastFailedRestartAt:     box.LastFailedRestartAt,
					LastRestartAt:           box.LastRestartAt,
					RestartState:            box.RestartState,
					LastExitCode:            box.LastExitCode,
					LastExitReason:          box.LastExitReason,
					NextRestartAt:           box.NextRestartAt,
				}
			}
		}
		cb.Containers = append(cb.Containers, cc)
	}
	if opt != nil && opt.GetPrivateWithCubeboxStore() {
		// Serialize a deep copy: MemoryLineage is mutated concurrently by
		// Commit/Pause under its own lock, and marshaling the live object
		// would race with those writers and could emit a half-updated tree.
		v, err := jsoniter.MarshalIndent(box.DeepCopy(), "", "    ")
		if err != nil {
			log.L.Errorf("marshal cubebox to json failed: %v", err)
		}
		cb.PrivateCubeboxStorageData = v
	}

	return cb
}

func checkToImageSelfdefineType(c *cubebox.Container, conf *cubebox.ContainerConfig) {
	_ = c
	_ = conf
}

type deadContainerCleaner struct {
	clock clock.Clock

	heartbeat clock.Ticker

	TTL            time.Duration
	systemCapacity int
}

func newDeadContainerCleaner(ttl time.Duration) *deadContainerCleaner {
	clk := &clock.RealClock{}
	return &deadContainerCleaner{
		clock:          clk,
		heartbeat:      clk.NewTicker(cleanerHeartBeat),
		TTL:            ttl,
		systemCapacity: 1000,
	}
}

var deadContainerCount = 0

func (s *service) destroyDeadContainers() {
	defer utils.Recover()
	rt := &CubeLog.RequestTrace{
		Action: "DeadGC",
		Caller: constants.CubeboxServiceID.ID(),
		Callee: s.engine.ID(),
	}

	ctx := CubeLog.WithRequestTrace(context.Background(), rt)
	ctx = log.WithLogger(ctx, log.NewWrapperLogEntry(log.AuditLogger.WithContext(ctx)))
	for range s.cleaner.heartbeat.C() {
		dc := slices.DeleteFunc(s.cubeboxMgr.cubeboxManger.List(), func(sb *cubeboxstore.CubeBox) bool {
			return s.resumeRollbackPending(sb.ID)
		})
		if len(dc) == 0 {
			continue
		}

		scanDeadContainer(ctx, dc, s.cubeboxMgr.client, s.cleaner.TTL)
	}
}

func scanDeadContainer(ctx context.Context, dc []*cubeboxstore.CubeBox, client *containerd.Client, ttl time.Duration) {
	now := time.Now()
	var tmpDeadCount = 0
	for _, cb := range dc {
		stepLog := log.G(ctx).WithFields(CubeLog.Fields{
			string(CubeLog.KeyInstanceId): cb.ID,
		})
		if cb.FirstContainer() == nil {
			continue
		}
		// Cubelet itself initiated the pause and already tracks the in-progress
		// state via PausingAt (CONTAINER_PAUSING) or PausedAt (CONTAINER_PAUSED).
		// Skip RecoverContainer here to avoid contending with pause_vm() on the
		// shim's sandbox mutex (ttrpc state() timeout) or overwriting the
		// in-flight pause status transitions.
		//
		// The same race exists for snapshot rollback: while updateTaskForRollback
		// runs, the shim holds its sandbox mutex doing delete_vm +
		// resume_vm_with_config. RollbackSandbox sets RollingBack on every
		// container's Status before invoking the shim and clears it via defer,
		// so DeadGC skips it to avoid ttrpc timeouts and status races.
		if status := cb.GetStatus(); status != nil {
			st := status.Get()
			if st.RollingBack {
				continue
			}
			switch st.State() {
			case cubebox.ContainerState_CONTAINER_CREATED:
				// Sandbox create is in flight: createCubeboxContainer saves the
				// cubebox into the store (state CONTAINER_CREATED, CreatedAt only)
				// BEFORE runContainer binds the containerd container/task and sets
				// StartedAt. In this window RecoverContainer -> loadStatus finds no
				// task yet and stamps Unknown=true / FinishedAt=now, which State()
				// ranks above StartedAt (see pkg/store/cubebox/status.go) -- so the
				// sandbox reads as terminated forever even after the task starts
				// RUNNING, breaking a follow-up pause with "sandbox is not running".
				// Create owns this phase (and its own failover/cleanup on failure),
				// so DeadGC skips it while create could still be running, exactly
				// like the PAUSING/RollingBack races. Past createStuckThreshold the
				// entry is genuinely stuck (task never bound) and safe to reap.
				if st.CreatedAt == 0 ||
					time.Since(time.Unix(0, st.CreatedAt)) < createStuckThreshold {
					continue
				}
			case cubebox.ContainerState_CONTAINER_PAUSED:
				// User-driven pause: a legitimate, possibly long-lived state.
				// Nothing for DeadGC to do.
				continue
			case cubebox.ContainerState_CONTAINER_PAUSING:
				// PAUSING is meant to be a short transient. While a pause is
				// genuinely in flight the shim holds its sandbox mutex, so a
				// state() query would time out or race with pause state
				// transitions -- within the safety window we still skip. Past
				// pausingStuckThreshold the pause is no longer running (e.g. the
				// cubelet restarted mid-pause and missed both the RPC and
				// /tasks/paused reconcile windows); reconcile once against the
				// shim's real status so the sandbox never stays stuck at PAUSING
				// forever.
				if st.PausingAt == 0 ||
					time.Since(time.Unix(0, st.PausingAt)) < pausingStuckThreshold {
					continue
				}
				reconcileStuckPausingSandbox(ctx, client, cb)
				continue
			}
		}
		ctx = namespaces.WithNamespace(ctx, cb.Namespace)
		ctr, err := cubes.RecoverContainer(ctx, client, cb, cb.FirstContainer())
		if err != nil {
			stepLog.Errorf("recheck container status %s error: %v", cb.FirstContainer().ID, err)
			continue
		}
		if ctr.Status.IsTerminated() {
			if ctr.Status.Status.FinishedAt == 0 {
				ctr.Status.Update(func(s cubeboxstore.Status) (cubeboxstore.Status, error) {
					s.FinishedAt = now.UnixNano()
					return s, nil
				})
			}
			if time.Unix(0, ctr.Status.Status.FinishedAt).Add(ttl).Before(now) {
				stepLog.Warnf("dead container %s is terminating and reach ttl time", ctr.ID)
				tmpDeadCount++
			}
		}
	}
	if deadContainerCount != tmpDeadCount {
		deadContainerCount = tmpDeadCount
		log.G(ctx).Errorf("dead container num %d", deadContainerCount)
	}
}

func getUserAgent(ctx context.Context) string {
	userAgent := constants.UserAgentDefaultValue
	md, ok := metadata.FromIncomingContext(ctx)
	if ok {
		for _, key := range md.Get(constants.UserAgentKey) {
			if key != "" {
				split := strings.Split(key, " ")
				userAgent = split[0]
				break
			}
		}
	}
	return userAgent
}
