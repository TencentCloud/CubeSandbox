// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package workflow

import (
	"context"
	"fmt"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"golang.org/x/sync/errgroup"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/netfile"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow/provider"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

type ReqContext interface {
	GetInstanceType() string
	GetMetric() []*Metric
	AddMetric(err error, id string, t time.Duration)
	GetSandboxID() string
	GetCPU() int64
	GetMemory() int64
	GetNumaNode() int32
}

var _ ReqContext = &BaseWorkflowInfo{}

type BaseWorkflowInfo struct {
	metricInfo

	SandboxID  string
	CPU        int64
	Memory     int64
	PCIMode    string
	NumaNode   int32
	IsRollBack bool
	AppID      int64
	Uin        string
	SubUin     string
}

func (b *BaseWorkflowInfo) GetSandboxID() string {
	return b.SandboxID
}

func (b *BaseWorkflowInfo) GetInstanceType() string {
	return ""
}

func (b *BaseWorkflowInfo) GetCPU() int64 {
	return b.CPU
}

func (b *BaseWorkflowInfo) GetMemory() int64 {
	return b.Memory
}

func (b *BaseWorkflowInfo) GetNumaNode() int32 {
	return b.NumaNode
}

func (b *BaseWorkflowInfo) GetPCIMode() string {
	return b.PCIMode
}

func (b *BaseWorkflowInfo) IsPCIPFMode() bool {
	return b.PCIMode == constants.PCIModePF
}

func (b *BaseWorkflowInfo) GetAppID() int64 {
	return b.AppID
}

func (b *BaseWorkflowInfo) GetUin() string {
	return b.Uin
}

func (b *BaseWorkflowInfo) GetSubUin() string {
	return b.SubUin
}

type InitInfo struct {
	BaseWorkflowInfo

	NetCIDR    string
	MVMInnerIP net.IP
	TapInitNum int
}

// VolumeRefEvent records a node-level plugin_volume reference-state change that
// must be reported back to CubeMaster so it can maintain a cross-node
// ref-count in t_cube_volume.
//
// An event is emitted ONLY when this node's reference state for the volume
// flips: Referenced=1 when the node started referencing it (node-local count
// 0→1) and Referenced=0 when it stopped (1→0). Repeat references on the same
// node (count 1→2, 2→1, …) do NOT produce an event.
type VolumeRefEvent struct {
	VolumeID            string `json:"volume_id"`
	Referenced          int    `json:"referenced"`
	CreateReportClaimed bool   `json:"create_report_claimed,omitempty"`
}

type CreateContext struct {
	BaseWorkflowInfo

	ReqInfo *cubebox.RunCubeSandboxRequest

	NetworkInfo provider.NetworkProvider

	StorageInfo interface{}

	CgroupInfo interface{}

	VolumeInfo interface{}

	Failover bool
	// RollbackTask assigns cleanup ownership to the service. Synchronous
	// volume failover also uses it to preserve runtime evidence.
	RollbackTask *rollback.Task
	// RollbackCompleted means synchronous failover finished all destroy steps.
	RollbackCompleted bool

	// Fatal bootstrap failures must finish rollback before replying, including
	// debug-disabled failover and restarts (which retain their disk/network).
	ForceSynchronousRollback bool

	// Local-only evidence consumed from a pause package before persisting req.
	PauseEnvdInitHash string

	// ReserveResources refines the early admission with the resolved host
	// demand before cgroup allocation. A non-nil callback also keeps failed
	// Create rollback synchronous so its reservation outlives partial resources.
	ReserveResources func(*cubeboxstore.ResourceWithOverHead) error

	// This pause resume does not fit the node.
	ResumeCapacityRejected bool

	UserData *cubeboxstore.UserData

	CubeBoxCreated bool
	NetFile        *netfile.CubeboxNetfile

	LocalRunTemplate *templatetypes.LocalRunTemplate

	// PluginVolumeIDs are the holders installed for this Create. Only the
	// successful response can take responsibility for a pending +1.
	PluginVolumeIDs             []string
	PluginVolumeAttachAttempted bool
	PluginVolumeAttachUncertain bool
	// A non-nil rollback slice confirms all holds were released. It can be
	// empty when this rollback did not end a reported node reference.
	PluginVolumeRollback []VolumeRefEvent

	// SnapshotMode is the artifact mode of the snapshot this sandbox is
	// created from. It is empty for ordinary creates and is always full for
	// pause/resume. Master supplies it through the typed proto field.
	SnapshotMode snapshotmode.Mode

	// SnapshotWritableLayer is the overlay upper ("disk/<id>") this create must mount.
	SnapshotWritableLayer string

	// PriorWritableLayer is the layer on the paused row Resume is replacing.
	PriorWritableLayer string

	// IsRestart rebuilds a sandbox that already has an ID, disk and network.
	// Plugins consult Retain and WantsSnapshotRestore instead of guessing.
	IsRestart         bool
	SavedContainerIDs map[int]string
	RestartPrior      *RestartPrior

	// PausedTombstone is the clean PAUSED row a Create-from-pause is about to
	// replace. The create flow deletes that row before the new one is saved, so
	// failover carries the snapshot into DestroyContext and puts it back: a
	// retry must still see a local PAUSED record, otherwise it is mistaken for
	// a cross-node restore and skips both resume admission and the shim
	// liveness gate.
	PausedTombstone *cubeboxstore.CubeBox

	// PausedTombstoneGuard tracks the store rows and epoch owned by this
	// PAUSED-replacement Create attempt so a late rollback leaves a newer
	// retry's row and resources alone.
	PausedTombstoneGuard *PausedTombstoneGuard
}

// PausedTombstoneGuard records the store rows belonging to one
// Create-from-pause attempt. All fields are read and written under
// cubebox's pausedTombstoneMu.
type PausedTombstoneGuard struct {
	Epoch       uint64
	OrigRow     *cubeboxstore.CubeBox
	CreatedRow  *cubeboxstore.CubeBox
	RestoredRow *cubeboxstore.CubeBox
}

func (b *CreateContext) GetInstanceType() string {
	if b.ReqInfo == nil {
		return ""
	}
	return b.ReqInfo.InstanceType
}

func (b *CreateContext) IsCreateSnapshot() bool {
	if b.ReqInfo == nil {
		return false
	}
	v, ok := b.ReqInfo.GetAnnotations()[constants.MasterAnnotationsAppSnapshotCreate]
	if !ok || v != "true" {
		return false
	}
	_, ok = b.GetSnapshotTemplateID()
	return ok
}

func (b *CreateContext) GetSnapshotMode() snapshotmode.Mode {
	if b == nil {
		return snapshotmode.Full
	}
	return snapshotmode.Normalize(b.SnapshotMode.String())
}

func (b *CreateContext) hasArtifactSnapshot() bool {
	if b == nil {
		return false
	}
	_, ok := b.GetSnapshotTemplateID()
	return ok
}

// IsRootfsOnlyRestore reports that Master asked for a full snapshot to be
// used for its rootfs alone. Only Master's internal rebuild paths set it; the
// public create entry strips it.
func (b *CreateContext) IsRootfsOnlyRestore() bool {
	if b == nil || b.ReqInfo == nil || b.IsCreateSnapshot() {
		return false
	}
	ann := b.ReqInfo.GetAnnotations()
	if !strings.EqualFold(strings.TrimSpace(ann[constants.MasterAnnotationRestoreRootfsOnly]), "true") {
		return false
	}
	return b.hasArtifactSnapshot()
}

// IsColdBoot reports that this create starts a brand-new VM instead of
// restoring guest memory. Restart, create-from-fs-only, and a rootfs-only
// restore of a full snapshot all qualify.
//
// It is the first predicate every other restore decision consults: a cold boot
// must never set app_snapshot_restore, a memory URL or a memory lineage.
func (b *CreateContext) IsColdBoot() bool {
	if b == nil || b.IsCreateSnapshot() {
		return false
	}
	if b.IsRestart {
		return true
	}
	if !b.hasArtifactSnapshot() {
		return false
	}
	return b.GetSnapshotMode().IsFsOnly() || b.IsRootfsOnlyRestore()
}

// IsColdBootFromSnapshot is the narrower CBRI decision: only a create from an
// fs-only snapshot reads the package (config.json/metadata.json). Restart
// reuses its retained disk and must stay on the ordinary create branch.
func (b *CreateContext) IsColdBootFromSnapshot() bool {
	return b.IsColdBoot() && !b.IsRestart && b.hasArtifactSnapshot()
}

func (b *CreateContext) IsRetoreSnapshot() bool {
	return b.WantsSnapshotRestore()
}

// IsPauseResume is true when Master asks Cubelet to recreate the same sandbox
// from a pause snapshot (cube.master.pause.snapshot.id). Distinct from
// create-from-template / create-from-normal-snapshot: guest memory already has
// container bind mounts, so Cubelet must not re-emit propagation exec.mount /
// umount annotations.
func (b *CreateContext) IsPauseResume() bool {
	if b == nil || b.ReqInfo == nil {
		return false
	}
	return strings.TrimSpace(b.ReqInfo.GetAnnotations()[constants.MasterAnnotationPauseSnapshotID]) != ""
}

// IsGuestMountRestore is true when Create restores a VM whose guest already
// has this sandbox's virtiofs mounts live in memory: pause resume or FromSnap.
// Create-from-template only has appsnapshot.template.id. That memory does not
// contain this sandbox's volumes, so Cubelet still sends mounts and the shim
// open_tree's them.
func (b *CreateContext) IsGuestMountRestore() bool {
	if b == nil || b.IsColdBoot() || b.ReqInfo == nil {
		return false
	}
	if b.IsPauseResume() {
		return true
	}
	return strings.TrimSpace(b.ReqInfo.GetAnnotations()[constants.MasterAnnotationRuntimeSnapshotID]) != ""
}

func (b *CreateContext) GetSnapshotTemplateID() (string, bool) {
	if b.ReqInfo == nil {
		return "", false
	}
	if b.GetInstanceType() != cubebox.InstanceType_cubebox.String() {
		return "", false
	}
	ann := b.ReqInfo.GetAnnotations()
	if v := strings.TrimSpace(ann[constants.MasterAnnotationRuntimeSnapshotID]); v != "" {
		return v, true
	}
	if ann[constants.MasterAnnotationJFSTemplateVariantPolicy] == constants.MasterJFSTemplateVariantPolicyV1 {
		if v := strings.TrimSpace(ann[constants.MasterAnnotationJFSTemplateVariantID]); v != "" {
			return v, true
		}
	}
	v, ok := ann[constants.MasterAnnotationAppSnapshotTemplateID]
	if ok && v != "" {
		return v, true
	}
	return "", false
}

// WantsSnapshotRestore reports whether this create should restore guest
// memory from a snapshot. A restart keeps the disk and cold-boots.
func (b *CreateContext) WantsSnapshotRestore() bool {
	if b == nil || b.IsColdBoot() || b.IsCreateSnapshot() {
		return false
	}
	return b.hasArtifactSnapshot()
}

func (b *CreateContext) IsCubeboxV2() bool {
	if b.ReqInfo == nil {
		return false
	}
	return b.ReqInfo.GetAnnotations()[constants.MasterAnnotationAppSnapshotVersion] == constants.AppSnapshotVersionV2
}

func (b *CreateContext) GetRegion() string {
	if b.ReqInfo == nil {
		return ""
	}
	v, ok := b.ReqInfo.GetAnnotations()[constants.MasterAnnotationsInsRegion]
	if !ok || v == "" {
		return ""
	}
	return v
}

func (b *CreateContext) GetQos(key string) (*disk.RateLimiter, error) {
	return GetQosFromReq(b.ReqInfo, key)
}

type metricInfo struct {
	mu   sync.Mutex
	stat []*Metric
}

func (m *metricInfo) GetMetric() []*Metric {
	return m.stat
}

func (m *metricInfo) AddMetric(err error, id string, t time.Duration) {
	m.mu.Lock()
	m.stat = append(m.stat, &Metric{id: id, err: err, duration: t})
	m.mu.Unlock()
}

type Metric struct {
	id       string
	err      error
	duration time.Duration
}

func (m Metric) ID() string {
	return m.id
}
func (m Metric) Error() error {
	return m.err
}
func (m Metric) Duration() time.Duration {
	return m.duration
}

type DestroyContext struct {
	BaseWorkflowInfo

	DestroyInfo *cubebox.DestroyCubeSandboxRequest

	// IsRestartDestroy keeps the sandbox ID's disk, network, volume metadata
	// and cubebox row. The VM, shim and cgroup are still torn down.
	// What is kept is decided only by Retain.
	IsRestartDestroy bool
	// Rollback owns durable evidence and retries for a same-ID resume cleanup.
	Rollback *rollback.Task

	// CreateVolumeRollback is set only while a failed Create is waiting for
	// its own cleanup. Storage sets PluginVolumeRollback once it proves release.
	CreateVolumeRollback *CreateContext

	// VolumeRefEvents collects node-level plugin_volume ref-count transitions
	// (1→0) observed during this destroy, to be reported to CubeMaster in the
	// destroy response ext_info.
	VolumeRefEvents []VolumeRefEvent

	// RestorePausedTombstone is set only by create failover. When non-nil, the
	// rollback must put this PAUSED row back instead of deleting the partially
	// created one.
	RestorePausedTombstone *cubeboxstore.CubeBox

	// PausedTombstoneGuard is the ownership guard of the failed Create this
	// rollback belongs to; see CreateContext.PausedTombstoneGuard.
	PausedTombstoneGuard *PausedTombstoneGuard

	// StalePausedTombstoneRollback is set by the cubebox destroy step when a
	// newer Create attempt already owns the sandbox ID. Remaining destroy steps
	// must be skipped so the live retry's network, storage and cgroup survive.
	StalePausedTombstoneRollback bool
}

func (b *DestroyContext) GetInstanceType() string {
	if b.DestroyInfo == nil || b.DestroyInfo.Filter == nil {
		return ""
	}
	return b.DestroyInfo.Filter.InstanceType
}

type CleanContext struct {
	BaseWorkflowInfo
}

const (
	flow_init    = "init"
	flow_create  = "create"
	flow_destroy = "destroy"
	flow_cleanup = "cleanup"
)

type Flow interface {
	ID() string
	Init(context.Context, *InitInfo) error
	Create(context.Context, *CreateContext) error
	Destroy(context.Context, *DestroyContext) error

	CleanUp(context.Context, *CleanContext) error
}

type Workflow struct {
	Name          string
	MaxConcurrent int64
	Limiter       *semaphore.Limiter
	Steps         []*Step
}

func (w *Workflow) ID() string { return w.Name }

func (w *Workflow) AppendStep(s *Step) { w.Steps = append(w.Steps, s) }

func (w *Workflow) GetOnFlyingRequest() int64 {
	return w.Limiter.Current()
}

func (w *Workflow) GetPeakRequest() int64 {
	return w.Limiter.Peak()
}

func (w *Workflow) SetLimit(limit int64) {
	w.MaxConcurrent = limit

	if oldLimit := w.Limiter.Limit(); oldLimit < 0 {
		CubeLog.Infof("cannot change the limit of unbounded workflow %v", w.Name)
		return
	} else if oldLimit != limit {
		CubeLog.Infof("set workflow %v limit from %v to %v", w.Name, oldLimit, limit)
		w.Limiter.SetLimit(limit)
	}
}

type Step struct {
	Name    string
	Actions []Flow
}

func (s Step) ID() string         { return s.Name }
func (s *Step) AppendFlow(f Flow) { s.Actions = append(s.Actions, f) }

type Engine struct {
	workflows   map[string]*Workflow
	cleanupFlow Flow
}

func (e *Engine) GetFlowOnFlyingRequests(name string) int64 {
	if flow, ok := e.workflows[name]; ok {
		return flow.GetOnFlyingRequest()
	}
	return 0
}

func (e *Engine) GetFlowPeakRequests(name string) int64 {
	if flow, ok := e.workflows[name]; ok {
		return flow.GetPeakRequest()
	}
	return 0
}

func (e *Engine) SetFlowLimit(name string, limit int64) {
	if flow, ok := e.workflows[name]; ok {
		flow.SetLimit(limit)
	}
}

func (e *Engine) AddCleaupFlow(f Flow) {
	e.cleanupFlow = f
}
func (e *Engine) AddFlow(k string, f *Workflow) {
	if e.workflows == nil {
		e.workflows = make(map[string]*Workflow)
	}
	e.workflows[k] = f
}

func tracesFlow(do string, ctx context.Context) bool {
	return do == flow_create || constants.IsFailoverOperation(ctx)
}

func startFlowSpan(do, name string, ctx context.Context, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !tracesFlow(do, ctx) {
		return ctx, noop.Span{}
	}
	return telemetry.StartIfTraced(ctx, name, trace.WithAttributes(attrs...))
}

func (e *Engine) run(do string, ctx context.Context, opts ReqContext) (err error) {
	if flow, ok := e.workflows[do]; ok {
		ctx, span := startFlowSpan(do, telemetry.SpanWorkflow, ctx,
			attribute.String(telemetry.AttrWorkflow, flow.ID()))
		defer func() {
			telemetry.End(span, err)
		}()

		start := time.Now()
		if !flow.Limiter.TryAcquire() {
			return ret.Errorf(errorcode.ErrorCode_ConcurrentFailed, "flow [%s] exceed limited", flow.ID())
		}
		if flow_create == do {
			rOpts := opts.(*CreateContext)
			rOpts.AddMetric(nil, constants.LimiterId, time.Since(start))
		} else if flow_destroy == do {
			rOpts := opts.(*DestroyContext)
			rOpts.AddMetric(nil, constants.LimiterId, time.Since(start))
		}

		defer flow.Limiter.Release()
		// Persist allocation only after a create slot is held, and before any
		// step can replace the PAUSED row or acquire resources.
		if flow_create == do {
			if task := opts.(*CreateContext).RollbackTask; task != nil {
				if err := task.BeginAllocation(); err != nil {
					return err
				}
			}
		}

		var continueCancel context.CancelFunc
		defer func() {
			if continueCancel != nil {
				continueCancel()
			}
		}()

		for _, step := range flow.Steps {
			if err := e.parallelRunSteps(do, ctx, opts, step); err != nil {

				if ret.IsErrorCode(err, errorcode.ErrorCode_PreConditionFailed) {
					if do != flow_create || opts.(*CreateContext).ReserveResources == nil {
						return err
					}
				}

				if flow_create == do {
					e.failCreate(ctx, opts.(*CreateContext))
				}

				if flow_destroy == do && !restartDestroyKeepsResources(opts) && !pausedTombstoneRollbackKeepsRow(opts) && opts.(*DestroyContext).Rollback == nil {
					e.cleanUp(ctx, opts)
				}

				return err
			}
			if flow_destroy == do {
				if dOpts, ok := opts.(*DestroyContext); ok && dOpts != nil && dOpts.StalePausedTombstoneRollback {
					return nil
				}
			}
			select {
			case <-ctx.Done():

				if ctx.Err() == context.Canceled || ctx.Err() == context.DeadlineExceeded {
					if flow_create == do {
						e.failCreate(ctx, opts.(*CreateContext))
					}
					// A restart destroy that spent its deadline inside an earlier
					// step still has to release cgroup and netfile before create.
					// User cancel stops here so delete does not race the restart.
					if flow_destroy == do && ctx.Err() == context.DeadlineExceeded && restartDestroyKeepsResources(opts) {
						if continueCancel != nil {
							continueCancel()
						}
						ctx, continueCancel = restartDestroyContinuation(ctx)
						continue
					}
					return ctx.Err()
				}
				return nil
			default:
			}
		}
		return nil

	} else {
		return fmt.Errorf("flow %v not implemented", do)
	}
}

// restartDestroyKeepsResources is true when this destroy is the first half of
// a restart. A failed step must not run cleanup: cleanup deletes the disk,
// network and cubebox row the next cold start still needs.
func restartDestroyKeepsResources(opts ReqContext) bool {
	d, ok := opts.(*DestroyContext)
	return ok && RetainFor(d).Storage
}

// pausedTombstoneRollbackKeepsRow is true when this destroy is rolling back a
// failed Create-from-pause. Enqueuing the sandbox ID into background GC would
// stamp UserMarkDeletedTime and delete the restored PAUSED tombstone (or tear
// down a later retry).
func pausedTombstoneRollbackKeepsRow(opts ReqContext) bool {
	d, ok := opts.(*DestroyContext)
	return ok && d != nil && d.IsRollBack && d.RestorePausedTombstone != nil
}

// restartDestroyContinueTimeout is a fresh window for destroy steps that did
// not run because an earlier step used up the caller's deadline.
const restartDestroyContinueTimeout = 60 * time.Second

// restartDestroyContinuation carries namespace, trace and the destroy value
// onto a live context. The parent is already expired, so this cannot derive
// from it.
func restartDestroyContinuation(parent context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if ns, ok := namespaces.Namespace(parent); ok && ns != "" {
		base = namespaces.WithNamespace(base, ns)
	}
	if constants.IsCubeRuntime(parent) {
		base = constants.WithRuntimeType(base, "io.containerd.cube")
	}
	if rt := CubeLog.GetTraceInfo(parent); rt != nil {
		base = CubeLog.WithRequestTrace(base, rt)
	}
	if dc, ok := parent.Value(KDestroyContext).(*DestroyContext); ok && dc != nil {
		base = context.WithValue(base, KDestroyContext, dc)
	}
	return context.WithTimeout(base, restartDestroyContinueTimeout)
}

func (e *Engine) cleanUp(ctx context.Context, opts ReqContext) {
	if e.cleanupFlow == nil {
		return
	}
	rt := CubeLog.GetTraceInfo(ctx).DeepCopy()

	rt.InstanceID = opts.GetSandboxID()
	rt.Callee = e.cleanupFlow.ID()
	ctxTmp := CubeLog.WithRequestTrace(ctx, rt)
	ctxTmp = log.ReNewLogger(ctxTmp)
	rOpts := &CreateContext{}
	rOpts.SandboxID = opts.GetSandboxID()
	if err := e.cleanupFlow.Create(ctxTmp, rOpts); err != nil {

		CubeLog.WithContext(ctxTmp).Fatalf("cleanupFlow.Create fatal error:%v", err)
	}
}

func (e *Engine) parallelRunSteps(do string, ctx context.Context, opts ReqContext, step *Step) error {

	rt := CubeLog.GetTraceInfo(ctx)
	if rt == nil {
		return fmt.Errorf("missing trace info in context")
	}
	stepCtx, stepSpan := startFlowSpan(do, telemetry.SpanStep, ctx,
		attribute.String(telemetry.AttrStep, step.ID()))
	eg, ctxWithCancel := errgroup.WithContext(stepCtx)
	for i := range step.Actions {
		flow := step.Actions[i]
		startGo := time.Now()
		eg.Go(func() (err error) {
			// Registered before HandleCrash so it runs after it on panic
			// unwinding, and records the error HandleCrash synthesised.
			actionCtx, actionSpan := startFlowSpan(do, telemetry.SpanAction, ctxWithCancel,
				attribute.String(telemetry.AttrWorkflow, do),
				attribute.String(telemetry.AttrAction, flow.ID()))
			defer func() {
				telemetry.End(actionSpan, err)
			}()
			defer recov.HandleCrash(func(panicError interface{}) {
				err = ret.Errorf(errorcode.ErrorCode_Unknown, "flow[%v] do %s panic :%v %v", flow.ID(), do, panicError, string(debug.Stack()))
			})
			start := time.Now()
			sRt := rt.DeepCopy()
			sRt.Callee = flow.ID()
			if opts != nil {
				sRt.InstanceID = opts.GetSandboxID()
			}
			ctxTmp := CubeLog.WithRequestTrace(actionCtx, sRt)
			ctxTmp = log.ReNewLogger(ctxTmp)
			switch do {
			case flow_init:
				rOpts := opts.(*InitInfo)
				err = flow.Init(ctxTmp, rOpts)
				rOpts.AddMetric(err, flow.ID(), time.Since(start))
			case flow_create:
				rOpts := opts.(*CreateContext)

				rOpts.AddMetric(err, constants.WorkflowID.ID(), time.Since(startGo))
				err = flow.Create(ctxTmp, rOpts)
				rOpts.AddMetric(err, flow.ID(), time.Since(start))
			case flow_destroy:
				rOpts := opts.(*DestroyContext)

				rOpts.AddMetric(err, constants.WorkflowID.ID(), time.Since(startGo))

				err = flow.Destroy(ctxTmp, rOpts)
				rOpts.AddMetric(err, flow.ID(), time.Since(start))
			case flow_cleanup:
				var rOpts *CleanContext
				if opts != nil {
					rOpts = opts.(*CleanContext)
				}
				err = flow.CleanUp(ctxTmp, rOpts)
			default:
				err = fmt.Errorf("unknown")
			}
			if err != nil {

				CubeLog.WithContext(ctxTmp).Errorf("[%v] fail:%v %v", flow.ID(), ret.FetchErrorCode(err), err)
			}
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		telemetry.End(stepSpan, err)
		return err

	}
	telemetry.End(stepSpan, nil)
	return nil
}

func (e *Engine) failCreate(ctx context.Context, opts *CreateContext) {
	if !opts.Failover && !opts.ForceSynchronousRollback {
		return
	}
	// Attached plugin volumes need a synchronous release receipt in the Create
	// response so Master can settle this attempt's admission reservation.
	if len(opts.PluginVolumeIDs) != 0 && !opts.PluginVolumeAttachUncertain && opts.PluginVolumeRollback == nil {
		e.failover(ctx, opts, true)
		return
	}
	if opts.ForceSynchronousRollback || opts.IsPauseResume() || opts.PausedTombstone != nil || opts.ReserveResources != nil {
		// Admitted creates retain their reservation until rollback completes.
		// Every pause resume, including a cross-node restore without a local
		// tombstone, must finish before Master can start its failure cleanup.
		// Same-node resume reuses the paused sandbox's ID. Finish rolling back
		// its partial allocations and restoring the PAUSED tombstone before
		// service.Create releases the per-sandbox lifecycle lock and resume
		// reservation, so an immediate retry neither collides with leftover
		// per-ID state nor races this rollback.
		e.failover(ctx, opts, false)
		return
	}
	// Other durable tasks are scheduled by the service; they must not also
	// enter generic asynchronous failover.
	if opts.RollbackTask != nil {
		return
	}
	go e.failover(ctx, opts, false)
}

func (e *Engine) failover(ctx context.Context, opts *CreateContext, reportVolumeRelease bool) {
	sandboxID := opts.GetSandboxID()
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		CubeLog.WithContext(ctx).Fatalf("fail over doing SandboxID:%v,error:%v", sandboxID, err)
		return
	}
	rt := CubeLog.GetTraceInfo(ctx)
	if rt == nil {
		CubeLog.WithContext(ctx).Fatalf("failover: missing trace info SandboxID: %v", sandboxID)
		return
	}

	failoverRt := rt.DeepCopy()
	failoverRt.Caller = e.ID()
	failoverRt.Action = "Destroy"
	failoverRt.CalleeAction = "Failover"
	failoverRt.Callee = e.ID()
	failoverRt.InstanceID = sandboxID

	// Use a fresh deadline for rollback while retaining the create trace parent.
	createCtx := ctx
	ctx = namespaces.WithNamespace(context.Background(), namespace)
	ctx = telemetry.DetachTrace(ctx, createCtx)
	timeout := config.GetCommon().CommonTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ctx = CubeLog.WithRequestTrace(ctx, failoverRt)
	destroyOpt := &DestroyContext{
		DestroyInfo: &cubebox.DestroyCubeSandboxRequest{
			RequestID:   uuid.New().String(),
			Annotations: map[string]string{},
		},
	}
	destroyOpt.IsRollBack = true
	destroyOpt.Rollback = opts.RollbackTask
	if reportVolumeRelease {
		destroyOpt.CreateVolumeRollback = opts
	}
	if failoverRt.RequestID != "" {
		destroyOpt.DestroyInfo.RequestID = failoverRt.RequestID
	}
	destroyOpt.SandboxID = sandboxID
	destroyOpt.DestroyInfo = &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sandboxID,
		RequestID: rt.RequestID,
	}
	ctx = context.WithValue(ctx, KDestroyContext, destroyOpt)
	ctx = constants.WithFailoverOperation(ctx)
	if opts.CubeBoxCreated {
		ctx = constants.WithCubeboxCreated(ctx)
	}
	// Hand the PAUSED tombstone and attempt guard to rollback so a failed
	// resume keeps its local record without clobbering a newer retry.
	destroyOpt.RestorePausedTombstone = opts.PausedTombstone
	destroyOpt.PausedTombstoneGuard = opts.PausedTombstoneGuard
	// A failed restart must not delete the disk and network the next attempt
	// (or the still-kept cubebox row) depends on.
	if opts.IsRestart {
		destroyOpt.IsRestartDestroy = true
	}
	log.G(ctx).Warnf("fail over doing SandboxID:%v", sandboxID)
	defer func() {
		if err != nil {
			if opts.RollbackTask != nil {
				log.G(ctx).Warnf("durable rollback retains cleanup ownership for %s: %v", sandboxID, err)
				return
			}
			if opts.IsRestart {
				log.G(ctx).Warnf("restart failover keeps sandbox %s: %v", sandboxID, err)
				return
			}
			if opts.PausedTombstone != nil {
				log.G(ctx).Warnf("paused-resume failover keeps tombstone %s: %v", sandboxID, err)
				return
			}
			e.cleanUp(ctx, opts)
		}
	}()
	defer recov.HandleCrash(func(panicError interface{}) {
		err = fmt.Errorf("%v", panicError)
		log.G(ctx).Fatalf("fail over Destroy  panic :%v %v", panicError, string(debug.Stack()))
	})
	if err = e.Destroy(ctx, destroyOpt); err != nil {
		if opts.RollbackTask != nil {
			// The deferred handler leaves failed cleanup with its durable owner.
			return
		}
		log.G(ctx).Fatalf("fail over Destroy fatal error:%v", err)
	} else {
		opts.RollbackCompleted = true
	}
}

func (s *Engine) ID() string { return constants.WorkflowID.ID() }

func (e *Engine) Init(ctx context.Context, opts *InitInfo) error {
	err := e.run(flow_init, ctx, opts)
	return err
}

func (e *Engine) Create(ctx context.Context, opts *CreateContext) error {
	// Reject unsupported admitted creates before entering the workflow.
	if opts != nil && opts.ReserveResources != nil && !opts.Failover {
		return ret.Err(errorcode.ErrorCode_Unknown, "admitted creates require failure rollback")
	}
	return e.run(flow_create, ctx, opts)
}

func (e *Engine) Destroy(ctx context.Context, opts *DestroyContext) error {
	err := e.run(flow_destroy, ctx, opts)
	return err
}

func (e *Engine) CleanUp(ctx context.Context, opts *CleanContext) error {
	if opts == nil {
		return e.run(flow_cleanup, ctx, nil)
	}
	return e.run(flow_cleanup, ctx, opts)
}
