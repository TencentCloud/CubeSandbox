// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	runtimeoptions "github.com/containerd/containerd/api/types/runtimeoptions/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	jsoniter "github.com/json-iterator/go"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/opencontainers/runtime-spec/specs-go"
	"k8s.io/apimachinery/pkg/api/resource"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	cubeconfig "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/config"
	cubelabels "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/labels"
	cristore "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/store/image"
	sandboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/store/sandbox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/util"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/cgroup"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/command"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/env"
	localnetfile "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/netfile"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/rlimit"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/rootfs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/runc"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/seccomp"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/sysctl"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/tmpfs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/uid"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/kernelcmdline"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/taskio"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/volumefile"
	cgroupp "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cgroup"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/services/images"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

const (
	cubeSharedBindRootPath = "/run/cube-bind-share"

	K8sEmptyDirPath = "kubernetes.io~empty-dir"
)

func init() {
	typeurl.Register(&cubeboxstore.CubeBox{},
		"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox", "CubeBox")
}

// pausedTombstoneContainerIDs returns containerd IDs that may remain after CoW
// pause post-cleanup (sandbox ID + any stored container IDs).
func pausedTombstoneContainerIDs(sb *cubeboxstore.CubeBox) []string {
	if sb == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	add(sb.ID)
	add(sb.SandboxID)
	for id, c := range sb.AllContainers() {
		add(id)
		if c != nil {
			add(c.ID)
		}
	}
	return ids
}

func (l *local) Create(ctx context.Context, opts *workflow.CreateContext) error {
	if opts == nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, "workflow.CreateContext nil")
	}
	realReq := opts.ReqInfo
	if len(realReq.Containers) == 0 {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, "should provide containers param")
	}

	startTime := time.Now()
	defer func() {
		if CubeLog.GetLevel() == CubeLog.DEBUG {
			log.G(ctx).WithFields(CubeLog.Fields{
				"req":      log.WithJsonValue(redactRunReqForDebug(realReq)),
				"duration": time.Since(startTime).String(),
			}).Debugf("create sandbox %s", opts.SandboxID)
		}
	}()

	if opts.IsCreateSnapshot() {
		sb, err := l.cubeboxManger.Get(ctx, opts.GetSandboxID())
		if err == nil && sb.SandboxID == opts.GetSandboxID() {
			return ret.Err(errorcode.ErrorCode_PreConditionFailed, "already exists")
		}
	}
	// Restart keeps the previous row on purpose; Save overwrites it.
	// Resume-from-pause reuses the same sandboxID. Only a fully PAUSED tombstone
	// may be replaced (not PAUSING — pause may still own the lifecycle lock /
	// cleanup). Reject PAUSING and other non-paused collisions as already exists.
	if !workflow.ReuseFor(opts).CubeboxMeta {
		if desired := strings.TrimSpace(realReq.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID]); desired != "" {
			if sb, err := l.cubeboxManger.Get(ctx, desired); err == nil && sb != nil && sb.SandboxID == desired {
				st := sb.GetStatus()
				if st != nil && st.Get().State() == cubebox.ContainerState_CONTAINER_PAUSED {
					// Everything below deletes the old sandbox's records, and this
					// row is the last place its shim identity survives: once it is
					// gone nothing on the host can match a still-running shim back
					// to the sandbox, and this attempt is handed a tap the old one
					// may still hold. So the eligibility wait runs before any of
					// this, at the create entry point — see gatePausedReplace in
					// service.go — and is deliberately not repeated here, where it
					// would run after the records it protects are already gone.
					// Resume replaces the paused row. Keep the restart bookkeeping
					// so the next report is newer than the one CubeMaster already has.
					if sb.RestartState != "" || sb.StatusSeq != 0 || sb.RestartCount != 0 || len(sb.OriginalRequest) > 0 {
						opts.RestartPrior = restartPriorFrom(sb)
					}
					opts.PriorWritableLayer = strings.TrimSpace(sb.RootfsWritableLayer)
					// Snapshot the clean PAUSED row before the delete marker is
					// written. The create flow deletes it below and only saves
					// the replacement much later; if anything fails in between,
					// rollback must put this row back or a retry would be
					// mistaken for a cross-node restore (see
					// restorePausedTombstone).
					l.snapshotPausedTombstoneForReplace(desired, sb, opts)
					// CDP user-delete hook requires UserMarkDeletedTime before store delete.
					if sb.UserMarkDeletedTime == nil {
						now := time.Now()
						sb.UserMarkDeletedTime = &now
						_ = l.cubeboxManger.SyncByID(ctx, desired)
					}
					// Pause post-cleanup may leave containerd metadata; wipe before recreate.
					_ = runc.Clean(ctx, desired)
					// A nil client means the container service was never wired
					// (plugin init not done, or a unit test driving this path
					// with a store stub). There is no containerd metadata to
					// wipe in that case, so skip instead of dereferencing it.
					if l.client != nil {
						for _, id := range pausedTombstoneContainerIDs(sb) {
							if err := l.client.ContainerService().Delete(ctx, id); err != nil && !errdefs.IsNotFound(err) {
								log.G(ctx).Warnf("replace paused sandbox: delete containerd %s: %v", id, err)
							}
						}
					}
					if delErr := l.cubeboxManger.Delete(ctx, &cubes.DeleteOption{CubeboxID: desired}); delErr != nil {
						return ret.Errorf(errorcode.ErrorCode_PreConditionFailed,
							"failed to replace paused sandbox %s: %v", desired, delErr)
					}
				} else {
					return ret.Err(errorcode.ErrorCode_PreConditionFailed, "already exists")
				}
			}
		}
	}
	opts.CubeBoxCreated = true
	if err := l.createContainers(ctx, opts); err != nil {
		return err
	}
	cgInfo, ok := opts.CgroupInfo.(*cgroupp.Info)
	if ok {
		if !config.GetCommon().DisableHostCgroup && !constants.GetDisableHostCgroup(ctx) {
			startTime := time.Now()
			err := cgroupp.SetCubeboxCgroupLimit(ctx, cgInfo.CgroupID, cgInfo.ResourceQuantity.HostCpuQ,
				cgInfo.ResourceQuantity.HostMemQ, cgInfo.UsePoolV2)
			if err != nil {
				err = ret.Errorf(errorcode.ErrorCode_SetCubeboxCgroupLimitFailed,
					"set cubebox cgroup limit error: %s", err)
				workflow.RecordCreateMetric(ctx, err, constants.CubeRunCgroupId, time.Since(startTime))
				return err
			}
			workflow.RecordCreateMetric(ctx, nil, constants.CubeRunCgroupId, time.Since(startTime))
			log.G(ctx).Debugf("set cubebox cgroup %s limit: mem %s, cpu %s", cgInfo.CgroupID,
				cgInfo.ResourceQuantity.HostMemQ.String(), cgInfo.ResourceQuantity.HostCpuQ.String())
		}
	}

	sandBox, err := l.cubeboxManger.Get(ctx, opts.GetSandboxID())
	if err != nil {
		log.G(ctx).Warnf("sandbox created but guest metrics epoch cannot be initialized: %v", err)
		return nil
	}
	if err := beginFreshGuestMetricsEpochBestEffort(
		ctx,
		l.cubeboxManger,
		sandBox,
		time.Now().UTC(),
	); err != nil {
		log.G(ctx).Warnf("sandbox created but guest metrics epoch is not yet persisted: %v", err)
	}

	return nil
}

type createContainerParam struct {
	ci      *cubeboxstore.Container
	cOpts   []containerd.NewContainerOpts
	ctxTmp  context.Context
	cntrReq *cubebox.ContainerConfig
}

// persistCreateResult turns a failed sandbox save into a create failure, and
// leaves an earlier create error in place. A save failure must not be reported
// as success, and it must not hide the error that already failed the create.
func persistCreateResult(sandboxID string, retE, saveErr error) error {
	if saveErr == nil || retE != nil {
		return retE
	}
	return ret.Err(errorcode.ErrorCode_UpdateLocalMetaDataFailed,
		fmt.Sprintf("persist sandbox %s after create: %v", sandboxID, saveErr))
}

func (l *local) createContainers(ctx context.Context, flowOpts *workflow.CreateContext) error {
	realReq := flowOpts.ReqInfo

	ociRuntime, err := l.getSandboxRuntime(realReq)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}

	sandBox := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID:           flowOpts.SandboxID,
			SandboxID:    flowOpts.SandboxID,
			Labels:       stripUserCubeMasterLabels(deepCopyStringMap(realReq.GetLabels())),
			Annotations:  realReq.GetAnnotations(),
			CreatedAt:    time.Now().UnixNano(),
			InstanceType: flowOpts.GetInstanceType(),
		},
		IP:                getSandboxIp(flowOpts),
		PortMappings:      getAllocatedPort(flowOpts),
		NumaNode:          0,
		Queues:            0,
		OciRuntime:        &ociRuntime,
		Version:           cubeboxstore.CurrentCubeboxVersion,
		RequestSource:     getUserAgent(ctx),
		LocalRunTemplate:  flowOpts.LocalRunTemplate,
		NetworkType:       realReq.GetNetworkType(),
		RuntimeHandler:    realReq.GetRuntimeHandler(),
		ExposedPorts:      append([]int64(nil), realReq.GetExposedPorts()...),
		CubeNetworkConfig: cloneCubeNetworkConfig(realReq.GetCubeNetworkConfig()),
	}
	if flowOpts.RestartPrior != nil && (flowOpts.IsRestart || flowOpts.RestartPrior.StatusSeq != 0 || flowOpts.RestartPrior.RestartCount != 0 || flowOpts.RestartPrior.LastExitReason != "" || len(flowOpts.RestartPrior.OriginalRequest) > 0) {
		applyRestartBookkeeping(sandBox, flowOpts.RestartPrior, flowOpts.IsRestart)
		if flowOpts.IsPauseResume() {
			markResumedAfterPause(sandBox)
		}
	} else if restartpolicy.KeepsRequest(realReq.GetRestartPolicy()) {
		if err := sandBox.SetOriginalRequest(realReq); err != nil {
			return err
		}
		sandBox.RestartState = restartpolicy.StateRunning
		// A brand-new sandbox is up from now: anchor its stability window.
		sandBox.StableSince = time.Now().UnixNano()
	}
	if sandBox.Metadata.Labels == nil {
		sandBox.Metadata.Labels = make(map[string]string)
	}

	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}
	sandBox.Namespace = ns
	ctx = namespaces.WithNamespace(ctx, ns)
	ctx = cubeboxstore.WithCubeBox(ctx, sandBox)

	log.G(ctx).Infof("create sandbox with namespace %s", sandBox.Namespace)

	if err := seedCubeBoxComponentVersionsFromRequest(sandBox, flowOpts); err != nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}
	if err := EnsureCubeBoxComponents(ctx, sandBox); err != nil {
		return err
	}
	if storageInfoNeedsRootfsResize(flowOpts.StorageInfo) {
		shimCap := l.resolveSandboxShimCapabilities(ctx, sandBox)
		guestCap := l.resolveSandboxGuestCapabilities(ctx, sandBox)
		if refusal := rootfsResizeRefusal(shimCap, guestCap); refusal != "" {
			return ret.Err(errorcode.ErrorCode_PreConditionFailed, refusal)
		}
	}

	if flowOpts.UserData != nil && flowOpts.UserData.K8sPod != nil {
		sandBox.GetOrCreatePodConfig().SetK8sPod(ctx, flowOpts.UserData.K8sPod)
	}

	l.storeNumaQueues(ctx, sandBox, flowOpts)
	applyCreateMemoryLineage(ctx, sandBox, flowOpts)
	if _, ok := flowOpts.GetSnapshotTemplateID(); ok && flowOpts.IsRetoreSnapshot() {
		// Resume-from-pause stamps pause snapshot id. Master strips this
		// key from user Create; only the thin Resume request carries it.
		// Resume still needs that package. CleanupTemplate no-ops while
		// this label is live. Next Pause or Destroy GCs it.
		if pauseID := strings.TrimSpace(realReq.GetAnnotations()[constants.MasterAnnotationPauseSnapshotID]); pauseID != "" {
			if sandBox.Labels == nil {
				sandBox.Labels = map[string]string{}
			}
			sandBox.Labels[constants.MasterAnnotationPauseSnapshotID] = pauseID
			if reqID := strings.TrimSpace(realReq.GetRequestID()); reqID != "" {
				sandBox.Labels["cube.master.resume.request_id"] = reqID
			}
		}
	}

	cgInfo, cgSet := flowOpts.CgroupInfo.(*cgroupp.Info)
	if cgSet {
		applyCgroupInfoToCubeBox(sandBox, cgInfo)
	}

	sandBox.Metadata.AddLabels(l.genListFilterLabels(ctx, realReq, sandBox))
	if err = l.createCubeboxContainer(ctx, flowOpts, realReq, sandBox); err != nil {
		return err
	}

	additionalSandboxOpt, err := l.genSandboxOptions(ctx, realReq, sandBox, flowOpts)
	if err != nil {
		return err
	}

	var (
		params    []createContainerParam
		sanboxlog = log.G(ctx).WithFields(CubeLog.Fields{
			"sandboxID": sandBox.ID,
		})
		containerNameArray []*cubebox.KeyValue
	)
	for _, c := range realReq.Containers {
		containerNameArray = append(containerNameArray, &cubebox.KeyValue{
			Key:   constants.MakeContainerIDEnvKey(c.Name),
			Value: c.Id,
		})
	}
	for i, cntrReq := range realReq.Containers {
		ci, err := sandBox.Get(cntrReq.Id)
		if err != nil {
			return ret.Err(errorcode.ErrorCode_CreateContainerFailed, fmt.Sprintf("get container info failed.%s", err.Error()))
		}
		var (
			additionalOpt []oci.SpecOpts
			containerLog  = sanboxlog.WithField("containerID", ci.ID)
		)
		ctxTmp := context.WithValue(ctx, constants.KCubeIndexContext, fmt.Sprint(i))
		ctxTmp = constants.WithImageSpec(ctxTmp, cntrReq.GetImage())
		ctxTmp = constants.WithFuncType(ctxTmp, ci.InstanceType)

		cntrReq.Envs = upsertRuntimeEnvs(cntrReq.Envs, containerNameArray...)

		start := time.Now()

		if isImageStorageMediaType(cntrReq, cubeimages.ImageStorageMediaType_ext4) &&
			sharedImageVolume(cntrReq.GetImage()) == "" {

			ctxTmp = constants.WithAppImageID(ctxTmp, cntrReq.GetImage().GetImage())
		}

		if oopt, err := l.containerOciSpec(ctxTmp, cntrReq, flowOpts, ci, sandBox); err == nil {
			additionalOpt = append(additionalOpt, oopt...)

			if ci.IsPod {
				additionalOpt = append(additionalOpt, additionalSandboxOpt...)
			}
		} else {
			containerLog.Errorf("create container oci spec failed.%s", err.Error())
			return err
		}

		cOpts, err := l.containerSpec(ctxTmp, sandBox, cntrReq, flowOpts, ci, additionalOpt)
		cOpts = append(cOpts,
			containerd.WithImageName(ci.Config.Image.Image),
		)
		if !ci.IsPod {
			cOpts = append(cOpts, containerd.WithSandbox(ci.SandboxID))
		}

		if ociRuntime.Type != "" {
			cOpts = append(cOpts, containerd.WithRuntime(ociRuntime.Type, &runtimeoptions.Options{}))
		}
		workflow.RecordCreateMetric(ctxTmp, err, constants.CubeContainerSpecId, time.Since(start))
		if err != nil {
			containerLog.Errorf("create container Spec failed.%s", err.Error())
			return err
		}
		params = append(params, createContainerParam{
			ci:      ci,
			cOpts:   cOpts,
			ctxTmp:  ctxTmp,
			cntrReq: cntrReq,
		})
	}

	vmCgroupEnabled := !config.GetCommon().DisableVmCgroup && !constants.GetDisableVMCgroup(ctx)
	syncUpdate := vmCgroupEnabled && needsSyncCgroupUpdate(sandBox.Annotations)

	postStartBudget := templatePostStartTimeout
	if err := func() (retE error) {
		sandBox.Lock()
		defer func() {
			saveErr := l.cubeboxManger.Save(ctx, sandBox)
			if saveErr != nil {
				log.G(ctx).Warnf("saveSandBoxInfo failed.%s", saveErr.Error())
			}
			// The record this Save writes is what destroy reads to decide
			// whether a shim may still hold the sandbox's resources, so
			// losing it must not be reported as a successful create.
			retE = persistCreateResult(sandBox.ID, retE, saveErr)
			sandBox.Unlock()
		}()

		for _, param := range params {
			ci := param.ci
			containerLog := sanboxlog.WithFields(CubeLog.Fields{
				"containerID": ci.ID,
				"isPod":       ci.IsPod,
			})
			err = func() (retE error) {
				containerLog := log.G(ctx).WithField("container-id", ci.ID)
				retE = l.runContainer(param.ctxTmp, sandBox, param.ci, param.cOpts, ociRuntime)
				withOciSpec := log.IsDebug() || retE != nil
				if ci.Container != nil && withOciSpec {
					info, err := ci.Container.Info(ctx, containerd.WithoutRefreshedMetadata)
					if err == nil {
						v, err := typeurl.UnmarshalAny(info.Spec)
						if err != nil {
							return fmt.Errorf("failed to unmarshal container spec with url %s: %w", info.Spec.GetTypeUrl(), err)
						}
						jsonstr := log.WithJsonValue(struct {
							containers.Container
							Spec interface{} `json:"Spec,omitempty"`
						}{
							Container: info,
							Spec:      v,
						})
						containerLog.Debugf("container-oci-spec: %s", jsonstr)
					}
				}
				if retE != nil {
					containerLog.Errorf("run container failed.%s", retE.Error())
				} else {
					containerLog.Debug("run container success")
				}
				return retE
			}()
			if err != nil {
				return fmt.Errorf("failed to run container %s: %w", param.ci.ID, err)
			}
			if err := l.finishStartedContainer(ctx, param, flowOpts, sandBox, syncUpdate, &postStartBudget); err != nil {
				return err
			}
			err = l.cbriManager.PostCreateContainer(ctx, sandBox, param.ci)
			if err != nil {
				containerLog.Errorf("post create container failed, err: %v", err)
			}
		}
		CaptureForCubeBox(sandBox)
		return nil
	}(); err != nil {
		return err
	}

	// Record what the components backing this sandbox declared they can do. Both
	// answers come from the artifacts of the versions it was started with.
	l.resolveSandboxShimCapabilities(ctx, sandBox)
	l.resolveSandboxGuestCapabilities(ctx, sandBox)

	if err := l.initEnvdForCreate(ctx, flowOpts, realReq, sandBox); err != nil {
		// The workflow owns rollback of runtime, network, storage and plugin
		// volumes, including the PAUSED tombstone / restart retention rules.
		// A local-only Destroy cannot replace that transaction.
		return err
	}

	pid := sandBox.Endpoint.Pid

	if cgSet {
		go func() {
			setCgroup(ctx, pid, cgInfo.CgroupID)
			sanboxlog.Debugf("set cgroup for sandbox success. shim pid: %d", pid)
		}()
	}

	if vmCgroupEnabled && !syncUpdate {
		for _, ci := range sandBox.AllContainers() {
			if err := updateCgroup(ctx, ci); err != nil {
				sanboxlog.Errorf("failed to update container %v cgroup: %v", ci.ID, err)
			}
		}
	}

	return nil
}

func (l *local) finishStartedContainer(
	ctx context.Context,
	param createContainerParam,
	flowOpts *workflow.CreateContext,
	sandBox *cubeboxstore.CubeBox,
	syncUpdate bool,
	postStartBudget *time.Duration,
) error {
	if syncUpdate {
		if err := updateCgroupSync(ctx, param.ci, sandBox.Annotations); err != nil {
			log.G(ctx).Errorf("failed to update resized container %v cgroup: %v", param.ci.ID, err)
			return ret.Errorf(errorcode.ErrorCode_SetCubeboxCgroupLimitFailed,
				"update resized container %v cgroup: %v", param.ci.ID, err)
		}
	}
	if err := runTemplatePostStart(param.ctxTmp, flowOpts, param.ci, postStartBudget); err != nil {
		return err
	}
	return l.doProbe(param.ctxTmp, param.cntrReq, param.ci)
}

func applyCgroupInfoToCubeBox(sandBox *cubeboxstore.CubeBox, info *cgroupp.Info) {
	if sandBox == nil || info == nil {
		return
	}
	sandBox.ResourceWithOverHead = &info.ResourceQuantity
	sandBox.CGroupPath = info.CgroupID
	sandBox.RestoreHostMetricsBaseline(info.HostMetricsBaseline)
	sandBox.HostMetricsBaselineMissingAtAssignment = info.HostMetricsBaselineMissingAtAssignment
}

func (l *local) genSandboxOptions(ctx context.Context, realReq *cubebox.RunCubeSandboxRequest, sandBox *cubeboxstore.CubeBox, flowOpts *workflow.CreateContext) ([]oci.SpecOpts, error) {
	var (
		additionalSandboxOpt []oci.SpecOpts
		err                  error
	)

	if !flowOpts.IsRetoreSnapshot() {
		additionalSandboxOpt, err = WithCubeFsAnnotation(ctx, realReq, sandBox)
		if err != nil {
			return nil, ret.WrapWithDefaultError(err, errorcode.ErrorCode_InvalidParamFormat)
		}
	}

	additionalSandboxOpt = append(additionalSandboxOpt, prepareVolumePmems(flowOpts))

	sOpts, err := l.genStorageMediumDefaultAnnotationOpt(ctx, flowOpts, sandBox)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "generate storage medium annotation failed: %v", err)
	}
	additionalSandboxOpt = append(additionalSandboxOpt, sOpts...)
	dnsLines, err := sandboxDNSLinesFromContainers(realReq)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "generate sandbox dns annotation failed: %v", err)
	}
	if len(dnsLines) > 0 {
		data, err := jsoniter.Marshal(dnsLines)
		if err != nil {
			return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "marshal dns lines failed: %v", err)
		}
		additionalSandboxOpt = append(additionalSandboxOpt, oci.WithAnnotations(map[string]string{
			constants.AnnotationsSandboxDNS: string(data),
		}))
	}
	err = l.genImageReferenceForCubebox(ctx, flowOpts, sandBox)
	if err != nil {
		return nil, fmt.Errorf("failed to generate image reference for cubebox: %w", err)
	}
	return additionalSandboxOpt, nil
}

func sandboxDNSLinesFromContainers(realReq *cubebox.RunCubeSandboxRequest) ([]string, error) {
	cfg, err := localnetfile.ResolveEffectiveDNSConfig(realReq)
	if err != nil {
		return nil, err
	}
	return cfg.AnnotationLines(), nil
}

func (l *local) genImageReferenceForCubebox(ctx context.Context, flowOpts *workflow.CreateContext, sandBox *cubeboxstore.CubeBox) error {
	if sandBox.ImageReferences == nil {
		sandBox.ImageReferences = make(map[string]cubeboxstore.ImageReference)
	}

	if flowOpts.StorageInfo != nil {
		_, _ = flowOpts.StorageInfo.(*storage.StorageInfo)
	}
	return nil
}

func (l *local) createCubeboxContainer(ctx context.Context, flowOpts *workflow.CreateContext, realReq *cubebox.RunCubeSandboxRequest, sandBox *cubeboxstore.CubeBox) error {
	sandBox.Volumes = cloneVolumesToSave(realReq.GetVolumes())
	for i, cntrReq := range realReq.Containers {
		isPod := i == 0
		_, cid := l.generateContainerID(ctx, flowOpts, i)

		if len(cntrReq.Annotations) == 0 {
			cntrReq.Annotations = make(map[string]string)
		}

		if flowOpts.NetFile != nil {
			cntrReq.Envs = upsertRuntimeEnvs(cntrReq.Envs, &cubebox.KeyValue{
				Key:   "HOSTNAME",
				Value: flowOpts.NetFile.Hostname,
			})
		}

		cntrReq.Id = cid
		createdAt := time.Now().UnixNano()
		ci := &cubeboxstore.Container{
			Metadata: cubeboxstore.Metadata{
				ID:           cntrReq.Id,
				Name:         cntrReq.Name,
				SandboxID:    sandBox.ID,
				Config:       makeContainerConfigToSave(cntrReq),
				CreatedAt:    createdAt,
				Namespace:    sandBox.Namespace,
				InstanceType: realReq.GetInstanceType(),
			},
			IP:              sandBox.IP,
			Status:          cubeboxstore.StoreStatus(cubeboxstore.Status{CreatedAt: createdAt}),
			IsPod:           isPod,
			RequestIndex:    i,
			RequestIndexSet: true,
		}

		if set := cntrReq.GetAnnotations()[constants.AnnotationsDebugStdout]; set == "true" {
			ci.IsDebugStdout = true
		}

		if isPod {
			sandBox.FirstContainerName = ci.ID
			sandBox.Config = makeContainerConfigToSave(cntrReq)
		}
		ci.AddAnnotations(ci.Metadata.Config.Annotations)
		sandBox.AddContainer(ci)
		err := l.prepareContainerFiles(ctx, sandBox, cntrReq, flowOpts, i)
		if err != nil {
			return fmt.Errorf("prepare container files failed: %w", err)
		}
	}

	if err := l.saveCreateRow(ctx, flowOpts, sandBox); err != nil {
		log.G(ctx).Warnf("saveSandBoxInfo failed.%s", err.Error())
		return ret.Err(errorcode.ErrorCode_UpdateLocalMetaDataFailed, err.Error())
	}
	return nil
}

func (l *local) generateContainerID(ctx context.Context, flowOpts *workflow.CreateContext, index int) (context.Context, string) {
	var cid string
	ctxTmp := context.WithValue(ctx, constants.KCubeIndexContext, strconv.Itoa(index))
	if saved := flowOpts.SavedContainerIDs[index]; saved != "" {
		if index == 0 {
			ctxTmp = context.WithValue(ctxTmp, CubeLog.KeyFunctionType, constants.ContainerTypeSandBox)
		} else {
			ctxTmp = context.WithValue(ctxTmp, CubeLog.KeyFunctionType, constants.ContainerTypeContainer)
		}
		return ctxTmp, saved
	}
	if index == 0 {
		ctxTmp = context.WithValue(ctxTmp, CubeLog.KeyFunctionType, constants.ContainerTypeSandBox)
		cid = flowOpts.GetSandboxID()
	} else {
		ctxTmp = context.WithValue(ctxTmp, CubeLog.KeyFunctionType, constants.ContainerTypeContainer)
		cid = utils.GenerateID()

		if flowOpts.IsCreateSnapshot() {
			if templateID, ok := flowOpts.GetSnapshotTemplateID(); ok {

				cid = templateID + "_" + strconv.Itoa(index)
			}

		}
	}
	if cid == "" {
		cid = utils.GenerateID()
	}
	return ctxTmp, cid
}

func (l *local) prepareContainerFiles(ctx context.Context, sandBox *cubeboxstore.CubeBox, containerReq *cubebox.ContainerConfig, flowOpts *workflow.CreateContext, i int) error {
	ci, err := sandBox.Get(containerReq.Id)
	if err != nil {
		return err
	}
	ctxTmp := context.WithValue(ctx, constants.KCubeIndexContext, fmt.Sprint(i))
	ctxTmp = constants.WithImageSpec(ctxTmp, containerReq.GetImage())
	mountsConfig := &virtiofs.CubeRootfsInfo{
		Mounts: []virtiofs.CubeRootfsMount{},
	}
	if ci.IsPod {
		ctxTmp = context.WithValue(ctxTmp, CubeLog.KeyFunctionType, constants.ContainerTypeSandBox)
	} else {
		ctxTmp = context.WithValue(ctxTmp, CubeLog.KeyFunctionType, constants.ContainerTypeContainer)
	}

	if isImageStorageMediaType(containerReq, cubeimages.ImageStorageMediaType_ext4) {
		if volName := sharedImageVolume(containerReq.GetImage()); volName != "" {
			devPath, sizeBytes, err := storage.AttachCubestorImageVolume(ctx, volName)
			if err != nil {
				return ret.Errorf(errorcode.ErrorCode_PullImageFailed, "attach cubestor image volume %s failed: %v", volName, err)
			}
			mountsConfig.PmemFile = devPath
			mountsConfig.PmemSize = int64(sizeBytes)
		} else {
			mountsConfig.PmemFile = pmem.GetRawImageFilePath(flowOpts.ReqInfo.GetInstanceType(), containerReq.GetImage().GetImage())
		}
		appendExt4NetfileMounts(mountsConfig, flowOpts, containerReq.Name)
	} else {
		var ovlShare []virtiofs.ShareDirMapping

		if flowOpts.NetFile != nil {
			netfileMapping := flowOpts.NetFile.ContainerVirtiofsDirMaping(containerReq.Name)
			if netfileMapping != nil {
				ovlShare = append(ovlShare, *netfileMapping)
			}
		}

		pullImage := func() error {
			_, err := l.criImage.EnsureImage(ctxTmp, containerReq.GetImage().GetImage(),
				containerReq.GetImage().GetUsername(),
				containerReq.GetImage().GetToken(),
				&runtime.PodSandboxConfig{})
			if err != nil {

				return fmt.Errorf("failed to ensure image %s: %w", containerReq.GetImage().GetImage(), err)
			}
			localImage, err := l.criImage.LocalResolve(ctxTmp, containerReq.GetImage().GetImage())
			if err != nil {
				return fmt.Errorf("failed to get local image %s: %w", containerReq.GetImage().GetImage(), err)
			}
			ci.Snapshotter = sandBox.OciRuntime.Snapshotter
			ci.SnapshotKey = localImage.ChainID

			if localImage.MediaType == "erofs" {
				return fmt.Errorf("erofs image is not supported in the open source build")
			}
			if len(localImage.HostLayers) == 0 {
				return fmt.Errorf("no host layers with raw image")
			}

			var ovlDir []virtiofs.ShareDirMapping
			ovlDir, err = rootfs.GenImageSharedDirs(localImage.HostLayers)
			if err != nil {
				return err
			}
			ovlShare = append(ovlShare, ovlDir...)

			return nil
		}
		if err := pullImage(); err != nil {
			return ret.Errorf(errorcode.ErrorCode_PullImageFailed, "pull image failed: %v", err)
		}
		if len(ovlShare) > 0 {
			mountsConfig.Overlay = virtiofs.GenOverlayMountConfig(ovlShare)
		}
	}

	mounts, err := l.prepareExternalVolume(ctx, containerReq, flowOpts)
	if err != nil {
		return ret.Errorf(errorcode.ErrorCode_CreateVolumeFailed, "prepare external volume failed: %v", err)
	}

	cubeMounts, err := virtiofs.GenMountConfig(mounts)
	if err != nil {
		return err
	}
	mountsConfig.Mounts = append(mountsConfig.Mounts, cubeMounts...)
	hostMounts, err := hostDirRootfsMounts(ctx, flowOpts, containerReq)
	if err != nil {
		return ret.Errorf(errorcode.ErrorCode_CreateVolumeFailed, "plan host-dir mounts failed: %v", err)
	}
	mountsConfig.Mounts = append(mountsConfig.Mounts, hostMounts...)

	ci.CubeRootfsInfo = mountsConfig
	return nil
}

// hostDirRootfsMounts renders the plan as container rootfs mounts for creates
// that build a new container. Memory restore and template builds use the
// propagation annotations instead. The source is the legacy channel name.
func hostDirRootfsMounts(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig) ([]virtiofs.CubeRootfsMount, error) {
	if flowOpts == nil || flowOpts.StorageInfo == nil {
		return nil, nil
	}
	if flowOpts.WantsSnapshotRestore() || flowOpts.IsCreateSnapshot() {
		return nil, nil
	}
	storageInfo, ok := flowOpts.StorageInfo.(*storage.StorageInfo)
	if !ok || storageInfo == nil {
		return nil, nil
	}
	plan, err := storageInfo.PlanHostDirMounts(ctx, containerReq.GetVolumeMounts())
	if err != nil {
		return nil, err
	}
	if len(plan) == 0 {
		return nil, nil
	}
	mounts := make([]virtiofs.CubeRootfsMount, 0, len(plan))
	for _, mount := range plan {
		options := []string{constants.MountOptBindRO}
		if mount.ReadOnly {
			options = append(options, constants.MountOptReadOnly)
		}
		mounts = append(mounts, virtiofs.CubeRootfsMount{
			VirtiofsID:     virtiofs.Channel(mount.ReadOnly),
			VirtiofsSource: mount.SourceSubdir,
			ContainerDest:  mount.ContainerPath,
			Type:           constants.MountTypeBind,
			Options:        options,
		})
	}
	return mounts, nil
}

func appendExt4NetfileMounts(
	mountsConfig *virtiofs.CubeRootfsInfo,
	flowOpts *workflow.CreateContext,
	containerName string,
) {
	if mountsConfig == nil || flowOpts == nil || flowOpts.NetFile == nil {
		return
	}

	netfileMounts := flowOpts.NetFile.ContainerVirtiofsMounts(containerName)
	if len(netfileMounts) == 0 {
		return
	}

	mountsConfig.Mounts = append(mountsConfig.Mounts, netfileMounts...)
}

func (l *local) getSandboxRuntime(req *cubebox.RunCubeSandboxRequest) (cubeconfig.Runtime, error) {
	runtimeHandler := req.GetRuntimeHandler()
	if req == nil || runtimeHandler == "" {
		runtimeHandler = l.config.DefaultRuntimeName
	}
	handler, ok := l.config.Runtimes[runtimeHandler]
	if !ok {
		return cubeconfig.Runtime{}, fmt.Errorf("no runtime for %q is configured", runtimeHandler)
	}
	return handler, nil
}

func WithCubeFsAnnotation(ctx context.Context,
	realReq *cubebox.RunCubeSandboxRequest, sandBox *cubeboxstore.CubeBox) ([]oci.SpecOpts, error) {
	var opts []oci.SpecOpts

	var (
		shareDirs []string
		rootfsC   []*virtiofs.CubeRootfsInfo
	)
	for _, ci := range sandBox.AllContainers() {
		shareDirs = append(shareDirs, ci.CubeRootfsInfo.ShareDirs()...)
		rootfsC = append(rootfsC, ci.CubeRootfsInfo)
	}

	if len(shareDirs) > 0 {
		virtiofsConfig, err := virtiofs.GenVirtiofsConfig(shareDirs)
		if err != nil {
			return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "generate virtiofs config failed: %v", err)
		}
		limit, err := workflow.GetQosFromReq(realReq, constants.MasterAnnotationsFSQos)
		if err != nil {
			return nil, err
		}
		if limit != nil {
			virtiofsConfig.RateLimiter = limit
		}

		if sandBox.VirtiofsMap == nil {
			sandBox.VirtiofsMap = make(map[string]*virtiofs.VirtiofsConfig)
		}
		sandBox.VirtiofsMap[constants.CubeDefaultNamespace] = virtiofsConfig
		vc, err := jsoniter.Marshal(virtiofsConfig)
		if err != nil {
			return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "marshal virtiofs config failed: %v", err)
		}
		fsstr := string(vc)
		sandBox.FirstContainer().AddAnnotations(map[string]string{constants.AnnotationsFSKey: fsstr})
		log.G(ctx).WithFields(CubeLog.Fields{
			"method":  "WithCubeFsAnnotation",
			"cube.fs": fsstr,
		}).Debugf("with cube fs annotation")
	}
	opts = append(opts, func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		if s.Annotations == nil {
			s.Annotations = make(map[string]string)
		}
		for k, v := range sandBox.FirstContainer().Annotations {
			if k == constants.AnnotationVMKernelCmdlineAppend {
				if err := kernelcmdline.ValidateUserParams(v); err != nil {
					return err
				}
			}
			if err := kernelcmdline.MergeAnnotation(s.Annotations, k, v); err != nil {
				return err
			}
		}
		return nil
	})
	return opts, nil
}

func (l *local) containerOciSpec(ctx context.Context, containerReq *cubebox.ContainerConfig,
	flowOpts *workflow.CreateContext, ci *cubeboxstore.Container,
	sandBox *cubeboxstore.CubeBox) (specOpts []oci.SpecOpts, err error) {

	specOpts = append(specOpts, container.GenOpt(ctx, containerReq)...)

	specOpts = append(specOpts, l.genRuntimeCfgAnnotationOpt(ctx, sandBox.OciRuntime, flowOpts)...)

	if opt, err := l.genHooksOpts(ctx, flowOpts, containerReq); err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "gen hooks opts failed: %v", err)
	} else {
		specOpts = append(specOpts, opt)
	}

	imageSpecConfig := &imagespec.ImageConfig{}
	if !isImageStorageMediaType(containerReq, cubeimages.ImageStorageMediaType_ext4) {
		var image cristore.Image
		image, err = l.criImage.LocalResolve(ctx, containerReq.GetImage().GetImage())
		if err != nil {
			return nil, ret.Errorf(errorcode.ErrorCode_ResolveLocalSpecFailed,
				"local resolve image %q: %v", containerReq.GetImage().Image, err)
		}
		imageSpecConfig = &image.ImageSpec.Config

		opts, err := rootfs.GenRootfsOpt(ctx, containerReq, &image)
		if err != nil {
			return nil, ret.Errorf(errorcode.ErrorCode_CreateContainerFailed, "generate rootfs options failed: %v", err)
		}
		specOpts = append(specOpts, opts...)
	}

	opts, err := l.cbriBeforeCreateContainer(ctx, flowOpts, sandBox, ci)
	if err != nil {
		return nil, cbriCreateError(err)
	}
	specOpts = append(specOpts, opts...)

	specOpts = append(specOpts, genGeneralContainerSpecOpt(ctx, containerReq, ci, imageSpecConfig)...)

	opt, err := l.prepareWritableRootfs(ctx, flowOpts, containerReq)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "prepare writable rootfs failed: %v", err)
	}
	specOpts = append(specOpts, opt)

	cgroupOpts, err := cgroup.GenOpt(ctx, containerReq)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "failed to gen resource: %s", err.Error())
	}
	specOpts = append(specOpts, cgroupOpts...)

	specOpts = append(specOpts, l.genCgroupAnnotationOpt(ctx, containerReq, flowOpts)...)

	netOpts, err := l.genNetworkAnnotationOpt(ctx, containerReq, flowOpts, ci)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "generate network annotation failed: %v", err)
	}
	specOpts = append(specOpts, netOpts...)

	opt, err = l.prepareVolume(ctx, containerReq, flowOpts, ci)
	if err != nil {
		return nil, ret.WrapWithDefaultError(err, errorcode.ErrorCode_CreateVolumeFailed)
	}
	specOpts = append(specOpts, opt)

	specOpts = append(specOpts, l.genVirtFsAnnotationOpt(ctx, flowOpts, ci.CubeRootfsInfo))
	return specOpts, nil
}

func (l *local) containerSpec(ctx context.Context, sandBox *cubeboxstore.CubeBox, containerReq *cubebox.ContainerConfig,
	flowOpts *workflow.CreateContext, ci *cubeboxstore.Container, additionalOpts []oci.SpecOpts,
) ([]containerd.NewContainerOpts, error) {
	var (
		cOpts []containerd.NewContainerOpts
	)

	if !constants.IsCubeRuntime(ctx) {
		containerdImage, err := l.criImage.EnsureImage(ctx, containerReq.GetImage().GetImage(),
			containerReq.GetImage().GetUsername(),
			containerReq.GetImage().GetToken(),
			&runtime.PodSandboxConfig{})
		if err != nil {

			return nil, err
		}
		if containerdImage == nil {
			return nil, ret.Err(errorcode.ErrorCode_ResolveLocalSpecFailed, "container image is empty")
		}
		cOpts = append(cOpts,
			containerd.WithSnapshotter(sandBox.OciRuntime.Snapshotter),
			containerd.WithNewSnapshot(ci.ID, containerdImage,
				snapshots.WithLabels(snapshots.FilterInheritedLabels(flowOpts.ReqInfo.GetAnnotations()))))
	}
	var s specs.Spec
	cOpts = append(cOpts,

		containerd.WithSpec(&s, additionalOpts...),
	)

	var extendsLabels = map[string]string{
		constants.LabelContainerImageMedia: containerReq.GetImage().GetStorageMedia(),
	}
	if isImageStorageMediaType(containerReq, cubeimages.ImageStorageMediaType_ext4) {
		extendsLabels[constants.LabelContainerImagePem] = ci.Metadata.Config.GetImage().Image
		sandBox.AddImageReference(cubeboxstore.ImageReference{
			ID:     ci.Metadata.Config.GetImage().Image,
			Medium: cubeimages.ImageStorageMediaType_ext4,
		})
	} else {
		storedImage, err := l.criImage.LocalResolve(ctx, containerReq.GetImage().GetImage())
		if err != nil {
			return nil, fmt.Errorf("local resolve image %q: %v", containerReq.GetImage().GetImage(), err)
		}
		maps.Copy(extendsLabels, storedImage.ImageSpec.Config.Labels)
		extendsLabels[constants.LabelContainerImageMedia] = containerReq.GetImage().GetStorageMedia()
		sandBox.AddImageReference(cubeboxstore.ImageReference{
			ID:         storedImage.ID,
			References: storedImage.References,
			Medium:     cubeimages.ImageStorageMediaType(cubeimages.ImageStorageMediaType_value[storedImage.MediaType]),
		})
	}

	containerType := cubelabels.ContainerKindContainer
	if ci.IsPod {
		containerType = cubelabels.ContainerKindSandbox
	}
	containerLabels := util.BuildLabels(nil, extendsLabels)

	containerLabels[constants.ContainerType] = containerType
	containerLabels[constants.LabelCriContainerType] = containerType
	containerLabels[constants.LabelCriSandboxID] = sandBox.ID
	ci.AddLabels(containerLabels)
	cOpts = append(cOpts, containerd.WithContainerLabels(containerLabels))

	return cOpts, nil
}

func (l *local) genContainerLabels(ci *cubeboxstore.Container, req *cubebox.RunCubeSandboxRequest) map[string]string {
	labels := make(map[string]string)
	if ci.IsPod {
		labels[constants.ContainerType] = constants.ContainerTypeSandBox
		for k, v := range req.GetLabels() {
			labels[k] = v
		}
	} else {
		labels[constants.ContainerType] = constants.ContainerTypeContainer
	}
	labels[constants.SandboxID] = ci.SandboxID
	return labels
}

func genGeneralContainerSpecOpt(ctx context.Context,
	containerReq *cubebox.ContainerConfig,
	ci *cubeboxstore.Container,
	imageSpecConfig *imagespec.ImageConfig,
) []oci.SpecOpts {
	var specOpts []oci.SpecOpts

	specOpts = append(specOpts, command.WithProcessArgs(containerReq, imageSpecConfig))

	specOpts = append(specOpts, uid.GenOpt(ctx, containerReq, imageSpecConfig)...)

	if containerReq.GetWorkingDir() != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(containerReq.GetWorkingDir()))
	} else if wkDir := imageSpecConfig.WorkingDir; wkDir != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(wkDir))
	}

	if containerReq.GetEnvs() != nil {
		specOpts = append(specOpts, env.GenOpt(ctx, containerReq, imageSpecConfig)...)
	}

	specOpts = append(specOpts, capability.GenOpt(ctx, containerReq)...)

	if containerReq.GetRLimit() != nil {
		specOpts = append(specOpts, rlimit.GenOpt(ctx, containerReq.GetRLimit().NoFile))
	}

	specOpts = append(specOpts, seccomp.GenOpt(ctx, containerReq.Syscalls))

	if containerReq.GetSysctls() != nil {
		specOpts = append(specOpts, sysctl.GenOpt(containerReq.GetSysctls()))
	}

	if ss := containerReq.GetSecurityContext(); ss != nil && ss.GetPrivileged() {
		specOpts = append(specOpts, oci.WithPrivileged)
	}

	specOpts = append(specOpts, genContainerAnnotationReq(ctx, containerReq, ci))

	if ci.IsDebugStdout {
		specOpts = append(specOpts, func() oci.SpecOpts {
			return func(ctx context.Context, client oci.Client, c *containers.Container, s *specs.Spec) error {
				return oci.WithTTY(ctx, client, c, s)
			}
		}())
		specOpts = append(specOpts, oci.WithAnnotations(map[string]string{
			constants.AnnotationsDebugStdout: "true",
		}))
	}

	if ss := containerReq.GetSecurityContext(); ss != nil && ss.GetNoNewPrivs() {
		specOpts = append(specOpts, oci.WithNoNewPrivileges)
	}

	return specOpts
}

// cbriCreateError maps a CBRI failure to the code this endpoint advertises:
// precondition failures (missing guest artifacts) keep their stable
// identifier, everything else keeps the historical generic 400.
func cbriCreateError(err error) error {
	if status, ok := ret.FromError(err); ok &&
		status.Code() == errorcode.ErrorCode_PreConditionFailed {
		return err
	}
	return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat,
		"cbri before create container failed: %v", err)
}

func (l *local) cbriBeforeCreateContainer(ctx context.Context,
	flowOpts *workflow.CreateContext,
	cubeBox *cubeboxstore.CubeBox,
	ci *cubeboxstore.Container) ([]oci.SpecOpts, error) {
	if ci.IsPod {
		return l.cbriManager.CreateSandbox(ctx, flowOpts)
	}
	return l.cbriManager.CreateContainer(ctx, cubeBox, ci)
}

func (l *local) cubeMsgMountOpt(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig,
	ci *cubeboxstore.Container) ([]oci.SpecOpts, error) {
	var Opts []oci.SpecOpts

	var mounts []specs.Mount
	if ci.IsPod {
		realReq := flowOpts.ReqInfo
		cubeMsgVolumeName := ""
		for _, v := range realReq.Volumes {
			if v.GetVolumeSource() == nil {
				continue
			}
			if v.GetVolumeSource().GetEmptyDir() == nil {
				continue
			}
			if v.GetVolumeSource().GetEmptyDir().GetMedium() == cubebox.StorageMedium_StorageMediumCubeMsg {
				log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s",
					v.GetVolumeSource().GetEmptyDir(), v.Name)
				cubeMsgVolumeName = v.Name
				break
			}
		}
		if cubeMsgVolumeName != "" {
			for _, v := range containerReq.VolumeMounts {
				if cubeMsgVolumeName == v.GetName() {
					mounts = append(mounts, specs.Mount{
						Type:        constants.MountTypeBind,
						Source:      constants.CubeMsgDevDefaultName,
						Destination: v.GetContainerPath(),
						Options: []string{
							constants.MountOptReadOnly, constants.MountPropagationRprivate, constants.MountOptBindRO,
						},
					})
					break
				}
			}
		}
	}

	if ci.IsDebugStdout {
		return append(Opts, oci.WithMounts(mounts)), nil
	}

	return append(Opts, oci.WithMounts(mounts)), nil
}

func prepareImagePmems(rootfsConfig []*virtiofs.CubeRootfsInfo) oci.SpecOpts {
	return func(ctx context.Context, client oci.Client, ctr *containers.Container, spec *oci.Spec) error {
		var tmpPmems []pmem.CubePmem
		for _, r := range rootfsConfig {
			if r.PmemFile != "" {
				fileInfo, err := os.Stat(r.PmemFile)
				if err != nil {
					return fmt.Errorf("prepareImagePmems failed to stat file %s: %v", r.PmemFile, err)
				}
				var fileSize int64
				if fileInfo != nil {
					fileSize = fileInfo.Size()
				}
				tmpPmems = append(tmpPmems, pmem.CubePmem{
					File:          r.PmemFile,
					DiscardWrites: true,
					SourceDir:     "/",
					FsType:        "ext4",
					Size:          fileSize,
					ID:            fmt.Sprintf("%s-%d", constants.AnnotationPmemContainerPrefix, len(tmpPmems)),
				})
			}
		}
		if len(tmpPmems) == 0 {
			return nil
		}

		if spec.Annotations == nil {
			spec.Annotations = make(map[string]string)
		}
		oldValues, ok := spec.Annotations[constants.AnnotationPmem]
		if ok {
			var pmemOpts []pmem.CubePmem
			if err := json.Unmarshal([]byte(oldValues), &pmemOpts); err != nil {
				return fmt.Errorf("failed to unmarshal pmem config: %v", err)
			}
			tmpPmems = append(tmpPmems, pmemOpts...)
		}

		pmemAnno, err := json.Marshal(tmpPmems)
		if err != nil {
			return fmt.Errorf("failed to marshal pmem config: %v", err)
		}

		spec.Annotations[constants.AnnotationPmem] = string(pmemAnno)
		log.G(ctx).Debugf("%s:%s", constants.AnnotationPmem, string(pmemAnno))
		return nil
	}
}

func prepareVolumePmems(flowOpts *workflow.CreateContext) oci.SpecOpts {
	return func(ctx context.Context, client oci.Client, ctr *containers.Container, spec *oci.Spec) error {
		var tmpPmems []pmem.CubePmem
		if flowOpts.VolumeInfo != nil {
			tmpInfo, ok := flowOpts.VolumeInfo.(*images.Info)
			if ok {
				for _, info := range tmpInfo.Volumes {
					if info.FileType == volumefile.FtLangExt4 {
						var fileSize int64
						fileInfo, err := os.Stat(info.FilePath)
						if err != nil {
							return fmt.Errorf("prepareVolumePmems failed to stat file %s: %v", info.FilePath, err)
						}
						if fileInfo != nil {
							fileSize = fileInfo.Size()
						}
						tmpPmems = append(tmpPmems, pmem.CubePmem{
							File:          info.FilePath,
							DiscardWrites: true,
							SourceDir:     "/",
							FsType:        "ext4",
							Size:          fileSize,
							ID:            fmt.Sprintf("%s-%d", constants.AnnotationPmemLangPrefix, len(tmpPmems)),
						})
					}
				}
			}
		}

		if len(tmpPmems) == 0 {
			return nil
		}

		if spec.Annotations == nil {
			spec.Annotations = make(map[string]string)
		}
		oldValues, ok := spec.Annotations[constants.AnnotationPmem]
		if ok {
			var pmemOpts []pmem.CubePmem
			if err := json.Unmarshal([]byte(oldValues), &pmemOpts); err != nil {
				return fmt.Errorf("failed to unmarshal pmem config: %v", err)
			}
			tmpPmems = append(tmpPmems, pmemOpts...)
		}

		pmemAnno, err := json.Marshal(tmpPmems)
		if err != nil {
			return fmt.Errorf("failed to marshal pmem config: %v", err)
		}
		log.G(ctx).Debugf("%s:%s", constants.AnnotationPmem, string(pmemAnno))
		spec.Annotations[constants.AnnotationPmem] = string(pmemAnno)
		return nil
	}
}

func (l *local) prepareVolumePmemsMounts(ctx context.Context, flowOpts *workflow.CreateContext,
	containerReq *cubebox.ContainerConfig) ([]oci.SpecOpts, error) {
	var mounts []specs.Mount
	if flowOpts.VolumeInfo != nil {
		tmpInfo, ok := flowOpts.VolumeInfo.(*images.Info)
		if ok && len(tmpInfo.Volumes) > 0 {
			for _, v := range containerReq.VolumeMounts {
				if file, ok := tmpInfo.Volumes[v.Name]; ok &&
					file.FileType == volumefile.FtLangExt4 {
					mounts = append(mounts, specs.Mount{
						Type:        constants.MountTypeBind,
						Source:      file.FilePath,
						Destination: v.ContainerPath,
						Options:     getMountOptions(v),
					})
				}
			}
		}
	}
	return append([]oci.SpecOpts{}, oci.WithMounts(mounts)), nil
}

// writableLayerSubdir is the overlay upper the guest mounts.
func writableLayerSubdir(flowOpts *workflow.CreateContext, containerID, index string) string {
	index = strings.TrimSpace(index)
	main := index == "" || index == "0"
	if main && flowOpts != nil && flowOpts.SnapshotWritableLayer != "" {
		return flowOpts.SnapshotWritableLayer
	}
	if !main && flowOpts != nil && flowOpts.IsRestart {
		if derived, ok := indexedWritableLayer(flowOpts.SnapshotWritableLayer, index); ok {
			return derived
		}
	}
	if flowOpts != nil && flowOpts.IsRestart && flowOpts.ReqInfo != nil {
		annotations := flowOpts.ReqInfo.GetAnnotations()
		templateID := strings.TrimSpace(annotations[constants.MasterAnnotationJFSTemplateVariantID])
		if templateID == "" {
			templateID = strings.TrimSpace(annotations[constants.MasterAnnotationAppSnapshotTemplateID])
		}
		if templateID != "" {
			if index == "" {
				index = "0"
			}
			return "disk/" + templateID + "_" + index
		}
	}
	return "disk/" + containerID
}

// indexedWritableLayer is "disk/<stem>_<index>" for a main layer "disk/<stem>_0".
func indexedWritableLayer(layer, index string) (string, bool) {
	const prefix = "disk/"
	name, ok := strings.CutPrefix(strings.TrimSpace(layer), prefix)
	if !ok || !strings.HasSuffix(name, "_0") {
		return "", false
	}
	stem := strings.TrimSuffix(name, "_0")
	if stem == "" || strings.ContainsAny(stem, `/\`) || strings.TrimSpace(index) == "" {
		return "", false
	}
	return prefix + stem + "_" + index, true
}

// rememberWritableLayer records the main container's upper. Side containers do not.
func rememberWritableLayer(cb *cubeboxstore.CubeBox, index, layer string) {
	if cb == nil {
		return
	}
	index = strings.TrimSpace(index)
	if index != "" && index != "0" {
		return
	}
	cb.RootfsWritableLayer = layer
}

func (l *local) prepareWritableRootfs(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig,
) (oci.SpecOpts, error) {
	if containerReq.GetSecurityContext().GetReadonlyRootfs() {
		return func(ctx context.Context, c1 oci.Client, c2 *containers.Container, s *oci.Spec) error {
			return nil
		}, nil
	}

	found := false
	volumeName := ""
	for _, ctrReq := range containerReq.GetVolumeMounts() {
		if ctrReq.ContainerPath == "/" {
			found = true
			volumeName = ctrReq.GetName()
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("writable rootfs should provide Container.VolumeMounts.container_path=\"/\" " +
			"param and volumes.empty_dir")
	}

	foundBlk := false
	blkPath := ""
	if flowOpts.StorageInfo != nil {
		tmpInfo, ok := flowOpts.StorageInfo.(*storage.StorageInfo)
		if ok && len(tmpInfo.Volumes) > 0 {
			for _, v := range tmpInfo.Volumes {
				if volumeName == v.Name {
					foundBlk = true
					blkPath = v.FilePath
					break
				}
			}
		}
	}
	if !foundBlk {
		return nil, fmt.Errorf("writable rootfs should provide RunCubeSandboxRequest.volumes param")
	}

	annotations := make(map[string]string)
	annotations[constants.AnnotationsRootfsWritableKey] = blkPath
	index, _ := ctx.Value(constants.KCubeIndexContext).(string)
	layer := writableLayerSubdir(flowOpts, containerReq.GetId(), index)
	annotations[constants.AnnotationsRootfsWlayerSubdir] = layer
	rememberWritableLayer(cubeboxstore.GetCubeBox(ctx), index, layer)
	log.G(ctx).Debugf("writable rootfs:%+v", blkPath)

	return oci.WithAnnotations(annotations), nil
}

func setCgroup(ctx context.Context, pid uint32, group string) {
	err := cgroupp.AddProc(group, uint64(pid))
	if err != nil {
		log.G(ctx).Errorf("add shim pid %d to cgroup %s failed: %v", pid, group, err)
	}
	log.G(ctx).Debugf("set cgroup proc success, pid: %d, cgroup: %s", pid, group)
}

func buildContainerLinuxResources(res *cubebox.Resource) (*specs.LinuxResources, error) {
	if res == nil {
		return nil, nil
	}
	cpuStr := res.GetCpuLimit()
	if cpuStr == "" {
		cpuStr = res.GetCpu()
	}
	if cpuStr == "" {
		return nil, nil
	}
	cpuQ, err := resource.ParseQuantity(cpuStr)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "cpu resource:%s", err.Error())
	}
	period := uint64(100000)
	quota := cpuQ.MilliValue() * 100
	return &specs.LinuxResources{
		CPU: &specs.LinuxCPU{Quota: &quota, Period: &period},
	}, nil
}

// buildResizedContainerLinuxResources builds the container cgroup update for a
// post-restore resized sandbox. Memory.Limit is included only when the target
// memory exceeds the snapshot's boot memory, leaving CPU-only resizes and
// ordinary sandboxes without a Memory.Limit write.
func buildResizedContainerLinuxResources(res *cubebox.Resource, annotations map[string]string) (*specs.LinuxResources, error) {
	out, err := buildContainerLinuxResources(res)
	if err != nil {
		return nil, err
	}
	bootMemMB, err := strconv.ParseInt(strings.TrimSpace(annotations[constants.MasterAnnotationVMSnapshotMemoryMB]), 10, 64)
	if err != nil || bootMemMB <= 0 {
		return out, nil
	}
	memStr := res.GetMemLimit()
	if memStr == "" {
		memStr = res.GetMem()
	}
	if memStr == "" {
		return out, nil
	}
	memQ, err := resource.ParseQuantity(memStr)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "mem resource:%s", err.Error())
	}
	limit := memQ.Value()
	if limit <= bootMemMB*1024*1024 {
		return out, nil
	}
	if out == nil {
		out = &specs.LinuxResources{}
	}
	out.Memory = &specs.LinuxMemory{Limit: &limit}
	return out, nil
}

// needsSyncCgroupUpdate reports whether container cgroup limits should be
// applied synchronously before startup hooks run: true only when this sandbox
// overrode the template's resource spec (stamped via snapshot boot-spec
// annotations), leaving unresized sandboxes on the original async CPU-only path.
func needsSyncCgroupUpdate(annotations map[string]string) bool {
	if len(annotations) == 0 {
		return false
	}
	return strings.TrimSpace(annotations[constants.MasterAnnotationVMSnapshotCPU]) != "" ||
		strings.TrimSpace(annotations[constants.MasterAnnotationVMSnapshotMemoryMB]) != ""
}

func applyContainerCgroupUpdate(ctx context.Context, ci *cubeboxstore.Container, res *specs.LinuxResources, ignoreNotFound bool) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	ctxTmp := CubeLog.WithRequestTrace(context.Background(), CubeLog.GetTraceInfo(ctx))
	ctxTmp = namespaces.WithNamespace(ctxTmp, namespace)
	ctxTmp, cancel := context.WithTimeout(ctxTmp, 2*time.Second)
	defer cancel()

	t, err := ci.Container.Task(ctxTmp, nil)
	if err != nil {
		if ignoreNotFound && errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("load task %q: %w", ci.Container.ID(), err)
	}
	if err := t.Update(ctxTmp, containerd.WithResources(res)); err != nil {
		return err
	}
	return nil
}

func updateCgroupSync(ctx context.Context, ci *cubeboxstore.Container, annotations map[string]string) error {
	res, err := buildResizedContainerLinuxResources(ci.Config.GetResources(), annotations)
	if err != nil || res == nil {
		return err
	}
	return applyContainerCgroupUpdate(ctx, ci, res, false)
}

func updateCgroup(ctx context.Context, ci *cubeboxstore.Container) error {
	res, err := buildContainerLinuxResources(ci.Config.GetResources())
	if err != nil || res == nil {
		return err
	}
	go runAsyncContainerCgroupUpdate(ctx, ci, res)
	return nil
}

func runAsyncContainerCgroupUpdate(ctx context.Context, ci *cubeboxstore.Container, res *specs.LinuxResources) {
	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(ctx).Errorf("update container %q cgroup panic: %v, stack: %s", ci.ID, panicError, string(debug.Stack()))
	})
	if err := applyContainerCgroupUpdate(ctx, ci, res, true); err != nil {
		log.G(ctx).Errorf("update container %q cgroup failed: %v", ci.ID, err)
	}
}

func (l *local) runContainer(
	ctx context.Context,
	cubebox *cubeboxstore.CubeBox,
	ci *cubeboxstore.Container,
	cOpts []containerd.NewContainerOpts,
	ociRuntime cubeconfig.Runtime) (err error) {

	start := time.Now()
	newContainer := l.newContainerFn
	if newContainer == nil {
		newContainer = l.client.NewContainer
	}
	containerCtx, endContainer := telemetry.Stage(ctx, telemetry.SpanRuntimeContainer)
	c, err := newContainer(containerCtx, ci.ID, cOpts...)
	if err != nil {
		endContainer(err)
		workflow.RecordCreateMetric(ctx, ret.Err(errorcode.ErrorCode_NewContainerMetaDataFailed, err.Error()),
			constants.CubeNewContainerId, time.Since(start))
		return ret.Err(errorcode.ErrorCode_NewContainerMetaDataFailed, fmt.Errorf("failed to create container [%s]: %w", ci.ID, err).Error())
	}
	endContainer(nil)
	workflow.RecordCreateMetric(ctx, err, constants.CubeNewContainerId, time.Since(start))

	ci.Container = c

	var ioCreater cio.Creator
	if ci.IsDebugStdout {
		ioCreater = taskio.New(false)
		debugStdout(ctx, ci.ID)
	} else {
		ioCreater = taskio.New(true)
	}

	var taskOpts []containerd.NewTaskOpts

	taskOpts = append(taskOpts, withRuntimePathOpt(cubebox))

	endpoint := cubebox.Endpoint
	if endpoint.IsValid() {
		taskOpts = append(taskOpts,
			containerd.WithTaskAPIEndpoint(endpoint.Address, endpoint.Version))
	}

	// Record the intent to spawn a shim before NewTask, and persist it right
	// away. Everything below can fail or be interrupted while the shim keeps
	// running; without this flag the destroy path cannot tell that apart from
	// a sandbox whose shim never started, and would release the tap/IP while
	// the process still holds them.
	//
	// The recorded pid is cleared at the same time. On resume it still holds
	// the previous incarnation, which has already exited — leaving it in place
	// would let the destroy path check that dead pid, find it gone, and clear
	// the sandbox while the shim started just below is alive.
	//
	// The timestamp is what keeps the flag from being a one-way door: the
	// destroy path treats an intent older than the configured TTL as stale
	// bookkeeping, so a record that never gets as far as a pid cannot block
	// cleanup for the life of the host.
	//
	// Written unconditionally rather than only when the endpoint is not already
	// in the intent shape: a retry must refresh the age, and a stale pid from a
	// previous incarnation must always be dropped here.
	withdrawIntent := func() {}
	if ci.IsPod {
		cubebox.Endpoint.ShimSpawned = true
		cubebox.Endpoint.ShimSpawnedAt = time.Now()
		cubebox.Endpoint.Pid = 0
		cubebox.Endpoint.PidStartTime = 0
		if err := l.cubeboxManger.Save(ctx, cubebox, cubes.WithNoEvent); err != nil {
			return ret.Err(errorcode.ErrorCode_UpdateLocalMetaDataFailed,
				fmt.Sprintf("record shim intent for %s: %v", ci.ID, err))
		}
		// Every return below now has to reconcile this record with what
		// actually happened: a handled failure means the intent is the only
		// trace, and leaving it behind is what made such a sandbox
		// un-reclaimable. withdrawIntent is cleared once the real endpoint is
		// durable.
		withdrawIntent = func() { l.withdrawShimIntent(ctx, cubebox, ci) }
		defer func() { withdrawIntent() }()
	}

	taskStart := time.Now()
	taskCtx, endTask := telemetry.Stage(ctx, telemetry.SpanRuntimeTask)
	task, err := c.NewTask(taskCtx, ioCreater, taskOpts...)
	if err != nil {
		// Reap for every container, not only the pod. CubeShim answers
		// "start" with a bare address, so containerd records the endpoint as
		// version 2, and ShimManager.Start runs the shim binary again for any
		// version < 3 even when the sandbox already exists. A workload
		// container therefore gets its own shim server, started with
		// -id <container id>, and that one leaks the same way when its
		// create fails. Match ci.ID, never the sandbox id.
		if survivors := reapOrphanShims(ctx, ci.ID); survivors > 0 && ci.IsPod {
			// The bundle is already gone, so withdrawShimIntent cannot see
			// these shims through the pid files. Keep the intent: it is what
			// stops the destroy path from releasing the tap, IP and volumes
			// a surviving shim may still hold.
			log.G(ctx).Errorf("shim intent for %s kept: %d orphan shim(s) could not be reaped",
				sandboxIdentity(cubebox), survivors)
			withdrawIntent = func() {}
		}
		taskErr := transformError(err)
		endTask(taskErr)
		return taskErr
	}
	endTask(nil)
	workflow.RecordCreateMetric(ctx, err,
		constants.CubeShimCreatetId,
		time.Since(taskStart))
	if ci.IsPod {
		shim, err := l.shims.Get(ctx, ci.ID)
		if err != nil {
			return ret.Err(errorcode.ErrorCode_ContainerNotFound, fmt.Sprintf("get shim %s failed, err: %v", ci.ID, err))
		}
		ep, v := shim.Endpoint()

		pid := task.Pid()
		// A bare pid is not an identity: pid numbers get recycled. Capture the
		// process start time alongside it so a later liveness check can tell
		// our shim from a stranger that inherited the number.
		startTime, err := readShimStartTime(ctx, ci.ID, int(pid))
		if err != nil {
			return ret.Err(errorcode.ErrorCode_LoadUserProcTimeout, err.Error())
		}

		cubebox.Endpoint = sandboxstore.Endpoint{
			Address:       ep,
			Version:       uint32(v),
			Pid:           pid,
			PidStartTime:  startTime,
			ShimSpawned:   true,
			ShimSpawnedAt: cubebox.Endpoint.ShimSpawnedAt,
		}
		// Persist the endpoint here, not only in the caller's deferred Save.
		// That Save logs and moves on, and a sandbox left as {ShimSpawned,
		// Pid: 0} is exactly the state that has no exit — a running shim whose
		// identity the destroy path can never establish.
		if err := l.cubeboxManger.Save(ctx, cubebox, cubes.WithNoEvent); err != nil {
			return ret.Err(errorcode.ErrorCode_UpdateLocalMetaDataFailed,
				fmt.Sprintf("persist shim endpoint for %s: %v", ci.ID, err))
		}
		withdrawIntent = func() {}
	}

	exitCh, err := task.Wait(ctx)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_WaitTaskFailed, err.Error())
	}
	ci.ExitCh = exitCh

	startCtx, endStart := telemetry.Stage(ctx, telemetry.SpanRuntimeStart)
	if err := task.Start(startCtx); err != nil {
		endStart(err)
		return ret.Err(errorcode.ErrorCode_StartTaskFailed, err.Error())
	}
	endStart(nil)

	ci.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
		status.Pid = task.Pid()
		status.StartedAt = time.Now().UnixNano()
		return status, nil
	})
	workflow.RecordCreateMetric(ctx, err,
		constants.CubeShimStartId,
		time.Since(taskStart))
	return nil
}

// shimIdentityReadAttempts bounds how long we try to read the shim's start
// time before giving up on the create. The read races the process's own exit,
// and a short retry costs nothing next to storing an identity we could not
// read: PidStartTime 0 leaves the record in the "provenance unknown" shape for
// the sandbox's whole life, and every later liveness check has to guess.
const shimIdentityReadAttempts = 3

// shimIdentityRetryDelay is the pause between those attempts.
const shimIdentityRetryDelay = 50 * time.Millisecond

func readShimStartTime(ctx context.Context, shimID string, pid int) (uint64, error) {
	var lastErr error
	for attempt := 1; attempt <= shimIdentityReadAttempts; attempt++ {
		identity, err := utils.ReadProcessIdentity(pid)
		if err == nil {
			return identity.StartTime, nil
		}
		lastErr = err
		if attempt == shimIdentityReadAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("read identity of shim %s (pid %d): %w", shimID, pid, ctx.Err())
		case <-time.After(shimIdentityRetryDelay):
		}
	}
	log.G(ctx).Errorf("read identity of shim %s (pid %d) failed after %d attempts: %v",
		shimID, pid, shimIdentityReadAttempts, lastErr)
	return 0, fmt.Errorf("read identity of shim %s (pid %d) after %d attempts: %w",
		shimID, pid, shimIdentityReadAttempts, lastErr)
}

// withdrawShimIntent puts the endpoint record back to "no shim was spawned"
// after a create failed with the intent already written.
//
// It refuses to do so while a live process can still be found for the sandbox.
// The flag is then the only thing stopping the destroy path from releasing a
// tap, IP and volumes that process is holding, so "we failed to record a pid"
// must not be downgraded to "nothing was ever spawned".
func (l *local) withdrawShimIntent(ctx context.Context, sb *cubeboxstore.CubeBox, ci *cubeboxstore.Container) {
	if sb == nil {
		return
	}
	if holder, ok := l.liveBundleHolder(ctx, sb); ok {
		log.G(ctx).Errorf("shim intent for %s kept: pid %d from %s is still running; "+
			"refusing to declare the sandbox unspawned", sandboxIdentity(sb), holder.pid, holder.source)
		return
	}
	sb.Endpoint.ShimSpawned = false
	sb.Endpoint.ShimSpawnedAt = time.Time{}
	sb.Endpoint.Pid = 0
	sb.Endpoint.PidStartTime = 0
	if err := l.cubeboxManger.Save(ctx, sb, cubes.WithNoEvent); err != nil {
		log.G(ctx).Errorf("withdraw shim intent for %s: %v; cleanup will refuse to reclaim it until "+
			"the intent TTL expires", sandboxIdentity(sb), err)
	}
	log.G(ctx).Infof("shim intent for %s withdrawn after failed create: no shim process was found", sandboxIdentity(sb))
}

// readBundleProcessIdentity is the pid read liveBundleHolder uses. It is a
// variable so a test can report a pid as unreadable without a live /proc entry.
var readBundleProcessIdentity = utils.ReadProcessIdentity

// liveBundleHolder looks for a live process named by this sandbox's shim bundle
// pid files. The shim writes those files about itself while it starts, so a
// live pid there is real evidence that a spawn happened.
func (l *local) liveBundleHolder(ctx context.Context, sb *cubeboxstore.CubeBox) (runtimePIDCandidate, bool) {
	for _, bundle := range resolveShimBundles(l, ctx, sb) {
		for _, name := range []string{shimPidFileName, vmmPidFileName} {
			path := filepath.Join(bundle, name)
			pid := readPidFile(path)
			if pid <= 1 || pid == os.Getpid() {
				continue
			}
			id, err := readBundleProcessIdentity(pid)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				// Unreadable is not proof of absence: keep the intent.
				return runtimePIDCandidate{pid: pid, source: path}, true
			}
			if id.Status() == utils.LivenessAlive {
				return runtimePIDCandidate{pid: pid, source: path}, true
			}
		}
	}
	return runtimePIDCandidate{}, false
}

func getMountOptions(mount *cubebox.VolumeMounts) []string {
	mOptions := []string{constants.MountOptBindRO}
	switch mount.GetPropagation() {
	case cubebox.MountPropagation_PROPAGATION_PRIVATE:
		mOptions = append(mOptions, constants.MountPropagationRprivate)
	case cubebox.MountPropagation_PROPAGATION_BIDIRECTIONAL:

		mOptions = append(mOptions, constants.MountPropagationRShared)

	case cubebox.MountPropagation_PROPAGATION_HOST_TO_CONTAINER:

		mOptions = append(mOptions, constants.MountPropagationRSlave)
	default:
		mOptions = append(mOptions, constants.MountPropagationRprivate)
	}

	if mount.GetReadonly() {
		mOptions = append(mOptions, "ro")
	} else {
		mOptions = append(mOptions, "rw")
	}
	if mount.GetSubPath() != "" {
		subpath := mount.GetSubPath()
		subpath = filepath.Clean(subpath)

		subpath = strings.TrimPrefix(subpath, "/")
		subpath = fmt.Sprintf("blk-cube-source=%s", subpath)
		mOptions = append(mOptions, subpath)
	}
	return mOptions
}

func (l *local) prepareVolume(ctx context.Context,
	c *cubebox.ContainerConfig,
	opts *workflow.CreateContext,
	ci *cubeboxstore.Container,
) (oci.SpecOpts, error) {
	var specOpts []oci.SpecOpts
	var mounts []specs.Mount

	mounts = append(mounts, tmpfs.GenMount(ctx, c)...)

	realReq := opts.ReqInfo

	tmpfsMap := make(map[string]int64)
	for _, v := range realReq.Volumes {
		if v.GetVolumeSource() != nil && v.GetVolumeSource().GetEmptyDir() != nil {
			vDir := v.GetVolumeSource().GetEmptyDir()
			if vDir.GetMedium() == cubebox.StorageMedium_StorageMediumMemory {
				size, err := resource.ParseQuantity(vDir.SizeLimit)
				log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s", vDir, v.Name)
				if err != nil {
					log.G(ctx).Errorf("valid EmptyDir SizeLimit")
					return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat,
						"invalid EmptyDir SizeLimit:%v", vDir.SizeLimit)
				}
				tmpfsMap[v.Name] = size.Value()
			}
		}
	}
	for _, v := range c.VolumeMounts {
		if size, ok := tmpfsMap[v.Name]; ok {
			mounts = append(mounts, tmpfs.GenSizeMountWithVolumeMount(ctx, v.ContainerPath, size, v)...)
		}
	}

	if constants.IsCubeRuntime(ctx) {
		if opts.StorageInfo != nil {
			tmpInfo, ok := opts.StorageInfo.(*storage.StorageInfo)
			if ok && len(tmpInfo.Volumes) > 0 {
				for _, v := range c.VolumeMounts {
					if v.ContainerPath == "/" {

						continue
					}
					if file, ok := tmpInfo.Volumes[v.Name]; ok {
						mounts = append(mounts, specs.Mount{
							Type:        constants.MountTypeBind,
							Source:      file.FilePath,
							Destination: v.ContainerPath,
							Options:     getMountOptions(v),
						})
					}
				}
			}
		}
	}

	mounts = append(mounts, l.prepareSandboxPathVolume(ctx, c, realReq)...)

	sOpts, err := l.prepareVolumeAnnotations(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("prepare cbs volume failed: %w", err)
	}
	specOpts = append(specOpts, sOpts...)

	sOpts, err = l.cubeMsgMountOpt(ctx, opts, c, ci)
	if err != nil {
		return nil, ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "prepare cubemsg mount failed: %v", err)
	}
	specOpts = append(specOpts, sOpts...)

	sOpts, err = l.prepareVolumePmemsMounts(ctx, opts, c)
	if err != nil {
		return nil, err
	}
	specOpts = append(specOpts, sOpts...)

	specOpts = append(specOpts, oci.WithMounts(mounts))

	if propagation, ok := c.Annotations[constants.AnnotationContaineRootfsPropagation]; ok {
		specOpts = append(specOpts, WithRootfsPropagation(propagation))
	}

	return oci.Compose(specOpts...), nil
}

func (l *local) prepareExternalVolume(ctx context.Context, c *cubebox.ContainerConfig, opts *workflow.CreateContext,
) ([]specs.Mount, error) {
	var mounts []specs.Mount

	if opts.VolumeInfo != nil {
		tmpInfo, ok := opts.VolumeInfo.(*images.Info)
		if ok && len(tmpInfo.Volumes) > 0 {
			for _, v := range c.VolumeMounts {
				if file, ok := tmpInfo.Volumes[v.Name]; ok &&
					file.FileType != volumefile.FtLangExt4 {
					mounts = append(mounts, specs.Mount{
						Type:        constants.MountTypeBind,
						Source:      file.FilePath,
						Destination: v.ContainerPath,
						Options:     getMountOptions(v),
					})
				}
			}
		}
	}

	cmounts, err := l.cbriManager.GetPassthroughMounts(ctx, opts)
	if err != nil {
		return nil, err
	}

	return append(mounts, cmounts...), nil
}

func (l *local) prepareSandboxPathVolume(ctx context.Context, c *cubebox.ContainerConfig, realReq *cubebox.RunCubeSandboxRequest,
) []specs.Mount {
	var mounts []specs.Mount
	hostPathVolumeSource := make(map[string]*cubebox.SandboxPathVolumeSource)
	for _, v := range realReq.Volumes {
		if v.GetVolumeSource() != nil && v.GetVolumeSource().GetSandboxPath() != nil {
			hostPathVolumeSource[v.Name] = v.GetVolumeSource().GetSandboxPath()
		}
	}
	if len(hostPathVolumeSource) == 0 {
		return mounts
	}

	for _, v := range c.VolumeMounts {
		if sp, ok := hostPathVolumeSource[v.Name]; ok {
			switch sp.GetType() {
			case cubebox.SandboxPathType_Cgroup.String():
				mounts = append(mounts, specs.Mount{
					Type:        constants.MountTypeBind,
					Source:      filepath.Join("/sys/fs/cgroup", path.Clean(sp.GetPath())),
					Destination: v.ContainerPath,
					Options: []string{
						constants.MountOptBind,
						constants.MountOptReadOnly, constants.MountOptNoDev,
						constants.MountOptNoSuid, constants.MountOptNoExec,
					},
				})
			case cubebox.SandboxPathType_Directory.String():
				t := constants.MountTypeBind
				mounts = append(mounts, specs.Mount{
					Type:        t,
					Source:      path.Clean(sp.GetPath()),
					Destination: v.ContainerPath,
					Options:     getMountOptions(v),
				})
			case cubebox.SandboxPathType_SharedBindMount.String():
				t := constants.MountTypeBindShared
				mounts = append(mounts, specs.Mount{
					Type:        t,
					Source:      path.Clean(sp.GetPath()),
					Destination: v.ContainerPath,
					Options:     getMountOptions(v),
				})
			}
		}
	}

	return mounts
}

func (l *local) prepareVolumeAnnotations(ctx context.Context, opts *workflow.CreateContext,
) ([]oci.SpecOpts, error) {
	_ = ctx
	if opts == nil || opts.StorageInfo == nil {
		return nil, nil
	}
	sInfo, ok := opts.StorageInfo.(*storage.StorageInfo)
	if !ok {
		return nil, nil
	}

	hasSystemDisk := sInfo.CubePCISystemDiskInfo != nil
	hasDataDisks := sInfo.CubePCIDiskInfo != nil && len(sInfo.CubePCIDiskInfo.PCIDisks) > 0
	if !hasSystemDisk && !hasDataDisks {
		return nil, nil
	}

	// CubeShim deserializes this annotation as a flat JSON array
	// (Vec<DeviceDisk>) in sandbox/config.rs; the system disk leads so its
	// index is stable, followed by the data disks in order.
	vfioDisks := make([]disk.CubePCIDisk, 0, 1)
	if hasSystemDisk {
		vfioDisks = append(vfioDisks, sInfo.CubePCISystemDiskInfo.PCISystemDisk)
	}
	if hasDataDisks {
		vfioDisks = append(vfioDisks, sInfo.CubePCIDiskInfo.PCIDisks...)
	}
	b, err := jsoniter.Marshal(vfioDisks)
	if err != nil {
		return nil, fmt.Errorf("marshal vfio disk info failed: %w", err)
	}
	return []oci.SpecOpts{oci.WithAnnotations(map[string]string{
		constants.AnnotationsVFIODisk: string(b),
	})}, nil
}

func isImageStorageMediaType(containerReq *cubebox.ContainerConfig, mediaType cubeimages.ImageStorageMediaType) bool {
	toCheck := containerReq.GetImage().GetStorageMedia()
	if toCheck == "" {
		toCheck = cubeimages.ImageStorageMediaType_docker.String()
	}

	return toCheck == mediaType.String()
}

func sharedImageVolume(spec *cubeimages.ImageSpec) string {
	return strings.TrimSpace(spec.GetAnnotations()[constants.MasterAnnotationRootfsImageVolume])
}

func (l *local) storeNumaQueues(ctx context.Context, cubebox *cubeboxstore.CubeBox, opts *workflow.CreateContext) {
	_ = ctx
	cubebox.NumaNode = opts.GetNumaNode()
	if opts.StorageInfo != nil {
		tmpInfo, ok := opts.StorageInfo.(*storage.StorageInfo)
		if ok {
			cubebox.Queues += tmpInfo.GetNICQueues()
		}
	}
	if cubebox.Labels == nil {
		cubebox.Labels = make(map[string]string)
	}
	cubebox.Labels[constants.LabelNumaNode] = fmt.Sprintf("%d", cubebox.NumaNode)
}

func withRuntimePathOpt(cubebox *cubeboxstore.CubeBox) containerd.NewTaskOpts {
	var runtimePath string
	if cubebox.OciRuntime != nil && cubebox.OciRuntime.Path != "" {
		runtimePath = cubebox.OciRuntime.Path
	}

	if cubebox.LocalRunTemplate != nil {
		if shim, ok := cubebox.LocalRunTemplate.Componts[templatetypes.CubeComponentCubeShim]; ok {
			if shim.Component.Path != "" {
				runtimePath = shim.Component.Path
			}
		}
	}
	if p, ok := cubebox.Annotations[constants.AnnotationCubeletInternalRuntimePath]; ok {
		runtimePath = p
	}
	return containerd.WithRuntimePath(runtimePath)
}

func (l *local) genHooksOpts(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig) (oci.SpecOpts, error) {
	_ = ctx
	return func(ctx context.Context, client oci.Client, ctr *containers.Container, spec *oci.Spec) error {
		if containerReq.Hooks == nil {
			return nil
		}
		if containerReq.Hooks.Prestart != nil {
			if spec.Hooks == nil {
				spec.Hooks = &specs.Hooks{}
			}
			for _, hook := range containerReq.Hooks.Prestart {
				if hook.Path == "" {
					return ret.Err(errorcode.ErrorCode_InvalidParamFormat, "hook path should be provided")
				}
				var timeout *int
				if hook.Timeout != nil {
					t := int(*hook.Timeout)
					timeout = &t
				}
				spec.Hooks.Prestart = append(spec.Hooks.Prestart, specs.Hook{
					Path:    hook.Path,
					Args:    hook.Args,
					Env:     hook.Env,
					Timeout: timeout,
				})
			}
		}
		return nil
	}, nil
}

// applyCreateMemoryLineage decides this row's memory lineage from the create
// request. It is the only place where request annotations may become a memory
// base, and only for a create that actually restores guest memory.
//
// Every row gets a non-nil lineage so "no base" is explicit and recovery never
// re-derives one from labels or annotations. A restart is a cold boot: it gets
// the empty lineage and therefore cannot inherit the pre-restart memory image.
//
// For restores, this is also the trusted moment for memory-base fingerprints
// (R1): the volume the VM is about to map is fingerprinted and the value is
// bound into the lineage, so every later incremental capture or overlay that
// reuses a base must match it (G1, see snapshot_base_memory.go). The volume
// itself was already verified against the snapshot catalog's publish-time
// fingerprint by the storage layer; a tampered package fails Create there
// instead of reaching this point.
func applyCreateMemoryLineage(ctx context.Context, cb *cubeboxstore.CubeBox, flowOpts *workflow.CreateContext) {
	if cb == nil {
		return
	}
	cb.MemoryLineage = &cubeboxstore.MemoryLineage{}
	if flowOpts == nil || flowOpts.IsRestart {
		return
	}
	snapshotID, ok := flowOpts.GetSnapshotTemplateID()
	if !ok || !flowOpts.IsRetoreSnapshot() {
		return
	}
	// The attached memory volume is the truth this VM starts from.
	restoredFP := createRestoreMemoryFingerprint(createRestoreMemoryVolURL(flowOpts))
	if restoredFP == "" {
		log.G(ctx).Warnf("memory lineage: restore of %s has no attachable memory fingerprint; capture tiers fall back to trust-on-first-use", snapshotID)
	} else {
		log.G(ctx).Infof("memory lineage: restore of %s fingerprinted at attach (%s)", snapshotID, restoredFP)
	}
	ancestorID := launchAncestorFromRequest(cb)
	if strings.TrimSpace(ancestorID) == strings.TrimSpace(snapshotID) {
		// Common shape (create-from-template, or a resume whose ancestor is
		// the restored package): one volume, one fingerprint.
		cb.BindLaunchAncestorOnceWithFingerprint(ancestorID, restoredFP)
	} else {
		// The ancestor is a different snapshot (e.g. resume of a
		// template-launched sandbox: ancestor = template, restore = pause
		// package). Its own volume must be fingerprinted separately; a
		// failure leaves the binding unrecorded and the capture gate falls
		// back to trust-on-first-use.
		cb.BindLaunchAncestorOnceWithFingerprint(ancestorID, resolveMemoryBaseFingerprintByID(ctx, cb, ancestorID))
	}
	// Runtime is what the next soft-dirty commit clones; restore stays pinned
	// to the image this VM was actually restored from.
	cb.BindRuntimeBaseWithFingerprint(snapshotID, restoredFP)
	cb.BindRestoreBaseWithFingerprint(snapshotID, restoredFP)
}

// createRestoreMemoryVolURL extracts the memory volume path the storage
// layer resolved for this restore. Empty for creates that restore no memory
// (rootfs-only templates, non-cow backends, cold boots).
func createRestoreMemoryVolURL(flowOpts *workflow.CreateContext) string {
	if flowOpts == nil || flowOpts.StorageInfo == nil {
		return ""
	}
	info, ok := flowOpts.StorageInfo.(*storage.StorageInfo)
	if !ok || info == nil {
		return ""
	}
	return strings.TrimSpace(info.RestoreMemoryVolURL)
}

// resolveMemoryBaseFingerprintByID fingerprints a snapshot's memory volume
// resolved from the local catalog. Empty on any failure: the caller binds
// without a fingerprint and the capture gate degrades to trust-on-first-use
// rather than failing the create.
func resolveMemoryBaseFingerprintByID(ctx context.Context, cb *cubeboxstore.CubeBox, snapshotID string) string {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" || cb == nil {
		return ""
	}
	backend, err := storageBackendFromAnnotations(cb.Annotations)
	if err != nil {
		return ""
	}
	obj, err := resolveMemoryObjectFromSnapshotID(ctx, backend, snapshotID)
	if err != nil {
		return ""
	}
	fp, err := fingerprintMemoryObject(obj)
	if err != nil {
		return ""
	}
	return fp
}
