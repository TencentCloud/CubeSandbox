// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/grpc/metadata"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images/ext4image"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	DefaultSnapshotDir = "/usr/local/services/cubetoolbox/cube-snapshot"

	DefaultCubeRuntimePath = "/usr/local/services/cubetoolbox/cube-shim/bin/cube-runtime"

	snapshotDefaultWorkTimeout = 5 * time.Minute
	snapshotResumeTimeout      = 30 * time.Second
)

// ensureCubestorSharedImageVolumes ensures any ext4 container image tagged for
// a Cubestor shared image volume is imported into the shared baseline before
// AppSnapshot boots the temporary VM.
func ensureCubestorSharedImageVolumes(ctx context.Context, createReq *cubebox.RunCubeSandboxRequest) error {
	if createReq == nil {
		return nil
	}
	seen := make(map[string]struct{})
	for _, c := range createReq.GetContainers() {
		if c.GetImage().GetStorageMedia() != cubeimages.ImageStorageMediaType_ext4.String() {
			continue
		}
		volName := sharedImageVolume(c.GetImage())
		if volName == "" {
			continue
		}
		if _, ok := seen[volName]; ok {
			continue
		}
		seen[volName] = struct{}{}
		spec := c.GetImage()
		if err := storage.EnsureCubestorImageVolume(ctx, volName, func(fetchCtx context.Context, dstPath string) error {
			return ext4image.DownloadPmemToPath(fetchCtx, dstPath, spec)
		}); err != nil {
			return err
		}
	}
	return nil
}

// detachedSnapshotWorkContext lets an in-flight frozen snapshot finish after
// client cancellation, while preserving the upstream deadline. When none is
// supplied, a five-minute default bounds the frozen work.
func detachedSnapshotWorkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(snapshotDefaultWorkTimeout)
	if parentDeadline, ok := ctx.Deadline(); ok {
		deadline = parentDeadline
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

type CubeboxSnapshotSpec struct {
	Resource    json.RawMessage `json:"resource,omitempty"`
	Disk        json.RawMessage `json:"disk,omitempty"`
	Pmem        json.RawMessage `json:"pmem,omitempty"`
	Kernel      string          `json:"kernel,omitempty"`
	ContainerID string          `json:"container_id,omitempty"`
}

type ResourceSpec struct {
	CPU    int `json:"cpu"`
	Memory int `json:"memory"`
}

func (s *service) AppSnapshot(ctx context.Context, req *cubebox.AppSnapshotRequest) (*cubebox.AppSnapshotResponse, error) {
	rsp := &cubebox.AppSnapshotResponse{
		Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}

	createReq := req.GetCreateRequest()
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.SpanImageAppSnapshot,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, createReq.GetRequestID()),
			attribute.String(telemetry.AttrTemplateID, createReq.GetAnnotations()[constants.MasterAnnotationAppSnapshotTemplateID]),
		))
	// Defer before recovery so it records the recovered response code.
	defer func() {
		span.SetAttributes(attribute.String(telemetry.AttrSandboxID, rsp.GetSandboxID()))
		telemetry.EndWithCode(span, int(rsp.GetRet().GetRetCode()))
	}()

	if createReq == nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "create_request is required"
		return rsp, nil
	}

	rsp.RequestID = createReq.RequestID

	if err := validateAppSnapshotAnnotations(createReq); err != nil {
		rerr, _ := ret.FromError(err)
		rsp.Ret.RetMsg = rerr.Message()
		rsp.Ret.RetCode = rerr.Code()
		return rsp, nil
	}

	logicalTemplateID := createReq.GetAnnotations()[constants.MasterAnnotationAppSnapshotTemplateID]
	rsp.TemplateID = logicalTemplateID
	if err := pathutil.ValidateSafeID(logicalTemplateID); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid templateID: %v", err)
		return rsp, nil
	}

	if !storage.IsCowBackend() {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = "AppSnapshot requires storage_backend=cubecow"
		return rsp, nil
	}
	backendRaw := req.GetBackend()
	if strings.TrimSpace(backendRaw) == "" {
		backendRaw = createReq.GetAnnotations()[constants.MasterAnnotationStorageBackend]
	}
	backend, err := resolveRequestStorageBackend(backendRaw)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	templateID := logicalTemplateID
	if (backend == cow.BackendJFS || backend == cow.BackendCubestor) &&
		createReq.GetAnnotations()[constants.MasterAnnotationJFSTemplateVariantPolicy] == constants.MasterJFSTemplateVariantPolicyV1 {
		templateID = strings.TrimSpace(createReq.GetAnnotations()[constants.MasterAnnotationJFSTemplateVariantID])
		if templateID == "" {
			rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
			rsp.Ret.RetMsg = fmt.Sprintf("annotation %s is required for a variant %s template",
				constants.MasterAnnotationJFSTemplateVariantID, backend)
			return rsp, nil
		}
		if err := pathutil.ValidateSafeID(templateID); err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
			rsp.Ret.RetMsg = fmt.Sprintf("invalid %s template variant ID: %v", backend, err)
			return rsp, nil
		}
		// Storage workflow plugins still read the established template-id
		// annotation. AppSnapshot is an internal one-shot request, so point its
		// temporary sandbox at the selected shared template variant.
		createReq.Annotations[constants.MasterAnnotationAppSnapshotTemplateID] = templateID
	}

	rt := &CubeLog.RequestTrace{
		Action:       "AppSnapshot",
		RequestID:    createReq.RequestID,
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       s.engine.ID(),
		CalleeAction: "AppSnapshot",
		AppID:        getAppID(createReq.Annotations),
		Qualifier:    getUserAgent(ctx),
	}

	ctx = CubeLog.WithRequestTrace(ctx, rt)

	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"step":              "appSnapshot",
		"templateID":        logicalTemplateID,
		"templateVariantID": templateID,
	})

	stepLog.Infof("AppSnapshotRequest: templateID=%s", templateID)

	defer recov.HandleCrash(func(panicError interface{}) {
		stepLog.Fatalf("AppSnapshot panic info:%s, stack:%s", panicError, string(debug.Stack()))
		rsp.Ret.RetMsg = string(debug.Stack())
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	})

	if backend == cow.BackendCubestor {
		if err := ensureCubestorSharedImageVolumes(ctx, createReq); err != nil {
			stepLog.Errorf("Failed to ensure cubestor shared image volume: %v", err)
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = fmt.Sprintf("failed to prepare cubestor image volume: %v", err)
			return rsp, nil
		}
	}

	stepLog.Info("Step 1: Creating cubebox...")
	createRsp, err := s.Create(ctx, createReq)
	if err != nil {
		stepLog.Errorf("Failed to create cubebox: %v", err)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to create cubebox: %v", err)
		return rsp, nil
	}

	if createRsp.Ret.RetCode == errorcode.ErrorCode_PreConditionFailed {
		stepLog.Warnf("Create cubebox failed with PreConditionFailed, trying to cleanup and retry...")

		expectedSandboxID := templateID + "_0"
		stepLog.Infof("Attempting to destroy existing sandbox: %s", expectedSandboxID)

		cleanupReq := &cubebox.DestroyCubeSandboxRequest{
			RequestID: createReq.RequestID,
			SandboxID: expectedSandboxID,
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		cleanupCtx = inheritIncomingMetadata(cleanupCtx, ctx)
		cleanupRsp, cleanupErr := s.Destroy(cleanupCtx, cleanupReq)
		cleanupCancel()

		if cleanupErr != nil {
			stepLog.Errorf("Cleanup destroy failed: %v", cleanupErr)
			rsp.Ret = createRsp.Ret
			return rsp, nil
		}
		if !ret.IsSuccessCode(cleanupRsp.Ret.RetCode) {
			stepLog.Errorf("Cleanup destroy failed: %s", cleanupRsp.Ret.RetMsg)
			rsp.Ret = createRsp.Ret
			return rsp, nil
		}
		stepLog.Infof("Cleaned up existing sandbox: %s, retrying create...", expectedSandboxID)

		createRsp, err = s.Create(ctx, createReq)
		if err != nil {
			stepLog.Errorf("Failed to create cubebox on retry: %v", err)
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = fmt.Sprintf("failed to create cubebox on retry: %v", err)
			return rsp, nil
		}
	}

	if !ret.IsSuccessCode(createRsp.Ret.RetCode) {
		stepLog.Errorf("Create cubebox failed: %s", createRsp.Ret.RetMsg)
		rsp.Ret = createRsp.Ret
		return rsp, nil
	}

	sandboxID := createRsp.SandboxID
	rsp.SandboxID = sandboxID
	stepLog = stepLog.WithFields(CubeLog.Fields{"sandboxID": sandboxID})
	stepLog.Infof("Cubebox created successfully: %s", sandboxID)

	snapshotSuccess := false
	temporaryCubeboxDestroyed := false
	var memoryObject *storage.CowSnapshotObject
	var rootfsObject *storage.CowSnapshotObject

	forceDestroyCubebox := func() {
		destroyCtx, destroyCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer destroyCancel()
		destroyCtx = inheritIncomingMetadata(destroyCtx, ctx)
		destroyCtx = CubeLog.WithRequestTrace(destroyCtx, rt)
		destroyCtx = namespaces.WithNamespace(destroyCtx, namespaces.Default)

		stepLog.Info("Cleanup: Force destroying cubebox...")
		forceDestroyReq := &cubebox.DestroyCubeSandboxRequest{
			RequestID: createReq.RequestID,
			SandboxID: sandboxID,
		}
		if destroyRsp, destroyErr := s.Destroy(destroyCtx, forceDestroyReq); destroyErr != nil {
			stepLog.Errorf("Force destroy failed: %v", destroyErr)
		} else if !ret.IsSuccessCode(destroyRsp.Ret.RetCode) {
			stepLog.Errorf("Force destroy failed: %s", destroyRsp.Ret.RetMsg)
		} else {
			stepLog.Info("Force destroy succeeded")
		}
	}

	defer func() {
		if !snapshotSuccess && !temporaryCubeboxDestroyed {
			forceDestroyCubebox()
		}
	}()

	cleanupSnapshotObjects := func() {
		cleanupCowSnapshotObjectsOn(ctx, stepLog, backend, memoryObject, rootfsObject)
	}

	stepLog.Info("Step 2: Getting cubebox spec...")
	spec, err := s.getCubeboxSnapshotSpec(ctx, sandboxID)
	if err != nil {
		stepLog.Errorf("Failed to get cubebox spec: %v", err)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to get cubebox spec: %v", err)
		return rsp, nil
	}
	stepLog.Infof("Cubebox spec retrieved: resource=%s, disk=%s, pmem=%s, kernel=%s",
		string(spec.Resource), string(spec.Disk), string(spec.Pmem), spec.Kernel)

	var resourceSpec ResourceSpec
	if err := json.Unmarshal(spec.Resource, &resourceSpec); err != nil {
		stepLog.Errorf("Failed to parse resource spec: %v", err)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to parse resource spec: %v", err)
		return rsp, nil
	}
	if resourceSpec.CPU <= 0 || resourceSpec.Memory <= 0 {
		stepLog.Errorf("Invalid resource spec: cpu=%d, memory=%d", resourceSpec.CPU, resourceSpec.Memory)
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid resource spec: cpu=%d, memory=%d", resourceSpec.CPU, resourceSpec.Memory)
		return rsp, nil
	}

	specDir := fmt.Sprintf("%dC%dM", resourceSpec.CPU, resourceSpec.Memory)
	layout, err := prepareSnapshotWorkLayout(backend, storage.SnapshotKindNormal, templateID, req.GetSnapshotDir(), specDir)
	if err != nil {
		stepLog.Errorf("Invalid snapshot path: %v", err)
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid snapshot path: %v", err)
		return rsp, nil
	}
	snapshotPath := layout.Home
	rsp.SnapshotPath = snapshotPath
	cleanupSnapshotObjectsOn := func(c context.Context) {
		cleanupCowSnapshotObjectsOn(c, stepLog, backend, memoryObject, rootfsObject)
		layout.discardTmpDir()
	}
	cleanupSnapshotObjects = func() { cleanupSnapshotObjectsOn(ctx) }
	memorySizeBytes := snapshotMemorySizeBytes(resourceSpec.Memory)
	stepLog.Infof("Step 3: Creating snapshot at path: %s", layout.Home)

	layout.discardTmpDir()
	if err := layout.prepareWork(ctx); err != nil {
		stepLog.Errorf("Failed to create snapshot dir: %v", err)
		cleanupSnapshotObjects()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to create snapshot dir: %v", err)
		return rsp, nil
	}

	memoryObject, snapshotType, err := prepareAppSnapshotMemoryArtifact(
		ctx, stepLog, backend, templateID, memorySizeBytes,
	)
	if err != nil {
		stepLog.Errorf("Failed to create template memory volume: %v", err)
		cleanupSnapshotObjects()
		if errors.Is(err, storage.ErrCowObjectAlreadyExists) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = fmt.Sprintf("template memory volume already exists: %v", err)
			return rsp, nil
		}
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to create template memory volume: %v", err)
		return rsp, nil
	}
	if err := validateSnapshotMemoryObject(memoryObject, memorySizeBytes); err != nil {
		cleanupSnapshotObjects()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}

	stepLog.Info("Step 4: Capturing sandbox snapshot through shim...")
	frozenCtx, frozenCancel := detachedSnapshotWorkContext(ctx)
	defer frozenCancel()
	cb, err := s.cubeboxMgr.cubeboxManger.Get(frozenCtx, sandboxID)
	if err != nil {
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to load sandbox for snapshot: %v", err)
		return rsp, nil
	}
	// Every restore of the template requires the very rootfs bytes its memory
	// is captured on: the catalog carries the manifest digests of the layered
	// EROFS template images. Capture them now: Step 5 destroys the temporary
	// sandbox, which empties cb's containers, before the catalog is written.
	rootfs, err := captureSandboxRootfs(cb)
	if err != nil {
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to read rootfs manifest digests for snapshot: %v", err)
		return rsp, nil
	}
	var snapshotErr, rootfsErr, resumeErr error
	shimCapability := s.resolveSandboxShimCapabilities(frozenCtx, cb)

	// Run the template's declared readiness probe immediately before the
	// snapshot transaction. Templates without a probe preserve the existing
	// AppSnapshot behavior.
	if err := s.verifyAppSnapshotReadiness(frozenCtx, sandboxID); err != nil {
		stepLog.Errorf("Snapshot readiness probe failed before capture: %v", err)
		cleanupSnapshotObjects()
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("snapshot readiness precondition failed: %v", err)
		return rsp, nil
	}

	// Initialize defaults before freezing guest memory. Legacy templates remain
	// on the create-time fallback until rebuilt with this evidence.
	envdHash, initErr := s.cubeboxMgr.initTemplateEnvd(frozenCtx, createReq, cb)
	if initErr != nil {
		cleanupSnapshotObjects()
		rsp.Ret.RetCode = errorcode.ErrorCode_ExecCommandInSandboxFailed
		rsp.Ret.RetMsg = fmt.Sprintf("initialize template envd: %v", initErr)
		return rsp, nil
	}

	// The legacy sequence: capture memory with the cube-runtime CLI, then commit
	// rootfs. Used both as the ordinary path for a shim below the coordinated
	// boundary and as the one-shot retry described below.
	runLegacy := func() (snapshotErr, rootfsErr error) {
		return runLegacySnapshot(
			func() error {
				return s.captureLegacyMemory(frozenCtx, cb, sandboxID, spec, layout.MetaWork, memoryObject.DevPath, snapshotType)
			},
			func() (err error) {
				rootfsObject, err = storage.CommitRootfsFromBuildFor(frozenCtx, backend, templateID)
				return err
			},
		)
	}

	if capturePathDecision(stepLog, shimCapability) {
		captureStarted := false
		var freezeLease *snapshotFreezeLease
		snapshotErr, rootfsErr, resumeErr = runSnapshotWithRootfs(func() error {
			captureStarted = true
			captureErr := s.captureSnapshotWithShim(
				frozenCtx, cb, templateID, layout.MetaWork,
				memoryObject.DevPath, snapshotType, "", snapshotmode.Full,
			)
			if captureErr == nil {
				captureErr = recordSnapshotPackage(layout.MetaWork, effectiveSandboxWritableLayer(cb), snapshotmode.CaptureVMPaused)
			}
			if shimRejectsCapture(captureErr, shimCapability) {
				captureStarted = false
			}
			if captureErr == nil {
				freezeLease = s.startSnapshotLeaseRenewal(frozenCtx, cb, templateID, frozenCancel)
			}
			return snapshotCaptureError(captureErr, shimCapability)
		}, func() error {
			var commitErr error
			rootfsObject, commitErr = storage.CommitRootfsFromBuildFor(frozenCtx, backend, templateID)
			if commitErr != nil {
				return commitErr
			}
			return frozenCtx.Err()
		}, func() error {
			var leaseErr error
			if freezeLease != nil {
				leaseErr = freezeLease.Stop()
			}
			if !captureStarted {
				return leaseErr
			}
			resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotResumeTimeout)
			defer cancel()
			return errors.Join(leaseErr, s.resumeSnapshotWithShim(resumeCtx, cb, templateID))
		})
		// The declaration was wrong for this shim: it rejected the action before
		// freezing the VM, so the transaction can be redone on the legacy path.
		// The legacy path never re-enters the coordinated one, so this retries once.
		if shouldRetryWithLegacy(snapshotErr, rootfsErr, snapshotmode.Full, shimCapability) {
			logShimDegradedToLegacy(stepLog, shimCapability)
			snapshotErr, rootfsErr = runLegacy()
		}
	} else {
		snapshotErr, rootfsErr = runLegacy()
	}
	if snapshotErr != nil || rootfsErr != nil {
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		if snapshotErr != nil {
			if errors.Is(snapshotErr, errSnapshotShimIncompatible) {
				rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			}
			rsp.Ret.RetMsg = fmt.Sprintf("failed to capture sandbox snapshot: %v", snapshotErr)
		} else if errors.Is(rootfsErr, storage.ErrCowObjectAlreadyExists) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = fmt.Sprintf("template rootfs already exists: %v", rootfsErr)
		} else {
			rsp.Ret.RetMsg = fmt.Sprintf("failed to create template rootfs snapshot: %v", rootfsErr)
		}
		if resumeErr != nil {
			rsp.Ret.RetMsg += fmt.Sprintf("; additionally failed to resume sandbox: %v", resumeErr)
		}
		return rsp, nil
	}
	if resumeErr != nil {
		stepLog.Errorf("Failed to resume cubebox after snapshot: %v", resumeErr)
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to resume sandbox after snapshot: %v", resumeErr)
		return rsp, nil
	}

	// Preserve the established post-capture version collection for every image.
	// Only successful /init before capture certifies the memory environment.
	envdVersion := templateEnvdVersion(createReq, s.collectEnvdVersion(ctx, sandboxID), envdHash)

	stepLog.Infof("Step 5: Destroying temporary cubebox (templateID=%s)...", templateID)
	destroyCtx, destroyCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer destroyCancel()
	destroyCtx = inheritIncomingMetadata(destroyCtx, ctx)
	destroyCtx = CubeLog.WithRequestTrace(destroyCtx, rt)
	destroyCtx = namespaces.WithNamespace(destroyCtx, namespaces.Default)

	destroyReq := &cubebox.DestroyCubeSandboxRequest{
		RequestID: createReq.RequestID,
		SandboxID: sandboxID,
	}

	failTemporaryDestroy := func(retCode errorcode.ErrorCode, retMsg string) (*cubebox.AppSnapshotResponse, error) {
		stepLog.Warn("Fallback: trying force destroy...")
		forceDestroyCubebox()
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = retCode
		rsp.Ret.RetMsg = retMsg
		return rsp, nil
	}

	destroyRsp, destroyErr := s.Destroy(destroyCtx, destroyReq)
	if destroyErr != nil {
		stepLog.Errorf("Temporary cubebox destroy failed: %v", destroyErr)
		return failTemporaryDestroy(errorcode.ErrorCode_Unknown, fmt.Sprintf("failed to destroy temporary cubebox: %v", destroyErr))
	}
	if !ret.IsSuccessCode(destroyRsp.Ret.RetCode) {
		stepLog.Errorf("Temporary cubebox destroy failed: %s", destroyRsp.Ret.RetMsg)
		return failTemporaryDestroy(destroyRsp.Ret.RetCode, fmt.Sprintf("failed to destroy temporary cubebox: %s", destroyRsp.Ret.RetMsg))
	}
	temporaryCubeboxDestroyed = true

	// Flush buffered VMM memory writes out of the kernel block-device page
	// cache before detaching and syncing to shared storage (matching
	// CommitSandbox and Pause).
	if storage.IsCubestorBackend(backend) && memoryObject != nil && memoryObject.Name != "" {
		if err := storage.FlushObjectCacheFor(ctx, backend, memoryObject.Name, memoryObject.Kind); err != nil {
			cleanupSnapshotObjects()
			layout.discardTmpDir()
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = fmt.Sprintf("failed to flush template memory cache: %v", err)
			return rsp, nil
		}
	}

	if err := deactivateCowSnapshotObjectsOn(ctx, stepLog, backend, memoryObject, rootfsObject); err != nil {
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to deactivate snapshot objects: %v", err)
		return rsp, nil
	}

	// A template must be complete in the shared store before it is announced as
	// READY. Runtime snapshots have the cubestorPublisher merging their package in
	// the background; template construction has nobody, so without this the
	// memory image would exist only in this node's local XFS overlay. A peer
	// cloning from the template would then read an empty shared image, and a
	// restart on a node without that overlay would silently boot a zeroed
	// memory. Publishing here is what makes the template usable off-node.
	if err := publishTemplateMemoryObject(ctx, stepLog, backend, memoryObject); err != nil {
		cleanupSnapshotObjects()
		layout.discardTmpDir()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to publish template memory to shared storage: %v", err)
		return rsp, nil
	}

	stepLog.Info("Step 6: Moving snapshot to final path...")
	if err := layout.publish(); err != nil {
		stepLog.Errorf("Failed to move snapshot to final path: %v", err)
		cleanupSnapshotObjects()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to move snapshot: %v", err)
		return rsp, nil
	}
	if err := storage.EnsureShimSpecDirLink(layout.Home, specDir); err != nil {
		stepLog.Errorf("Failed to expose shim spec dir: %v", err)
		cleanupSnapshotObjects()
		os.RemoveAll(snapshotPath) // NOCC:Path Traversal()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to expose shim spec dir: %v", err)
		return rsp, nil
	}

	rsp.RootfsVol = rootfsObject.Name
	rsp.MemoryVol = memoryObject.Name
	rsp.RootfsKind = rootfsObject.Kind
	rsp.MemoryKind = memoryObject.Kind
	rsp.RootfsSizeBytes = rootfsObject.SizeBytes
	// Preserve component versions captured when the sandbox was created.
	// Missing values may be filled from the live toolbox, but existing pins
	// must not be replaced after a host upgrade.
	CaptureForCubeBox(cb)
	frozenVersions := cloneStringMap(cb.ComponentVersions)
	versions := guestEnvironmentVersionsFromCubeBox(cb)
	rsp.GuestImageVersion = versions.GuestImage
	rsp.AgentVersion = versions.Agent
	rsp.KernelVersion = versions.Kernel
	rsp.ShimVersion = versions.Shim
	rsp.EnvdVersion = envdVersion

	// Persist the catalog entry so subsequent create-from-template and
	// CleanupTemplate calls can resolve physical refs locally. The build
	// rootfs name is deterministic on cubelet side; we record it so cleanup
	// works even if the live volume has already been removed by other paths.
	catalog, catalogErr := buildTemplateSnapshotCatalogEntry(
		templateID, specDir, layout, rootfsObject, memoryObject, frozenVersions, envdHash, rootfs,
	)
	if catalogErr == nil {
		catalogErr = storage.WriteSnapshotCatalogFor(backend, catalog)
	}
	if catalogErr != nil {
		// A template on layered EROFS images cannot be restored without the
		// digests its catalog carries, so its catalog is as required as a
		// shared template's.
		if backend == cow.BackendJFS || backend == cow.BackendCubestor || rootfs.needsCatalog() {
			cleanupCtx, cleanupCancel := detachedSnapshotWorkContext(ctx)
			defer cleanupCancel()
			cleanupSnapshotObjectsOn(cleanupCtx)
			os.RemoveAll(snapshotPath) // NOCC:Path Traversal()
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = fmt.Sprintf("failed to persist %s template catalog: %v", backend, catalogErr)
			return rsp, nil
		}
		// Catalog write failures do not invalidate the snapshot: master will
		// still receive the physical references in the response and the
		// deterministic-name cleanup fallback keeps working. Log loudly so
		// operators notice drift between master and cubelet local view.
		stepLog.Warnf("failed to persist snapshot catalog for %s: %v", templateID, catalogErr)
	}
	// JFS templates become eligible for cross-node use when this call succeeds.
	// The builder must drain its writeback cache before Master publishes READY.
	if err := waitJFSTemplateUpload(ctx, backend, templateID); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("jfs template is not shared-ready: %v", err)
		return rsp, nil
	}
	snapshotSuccess = true

	stepLog.Infof("AppSnapshot completed successfully: snapshotPath=%s", snapshotPath)
	rsp.Ret.RetMsg = "success"
	return rsp, nil
}

func inheritIncomingMetadata(dst context.Context, src context.Context) context.Context {
	if md, ok := metadata.FromIncomingContext(src); ok {
		return metadata.NewIncomingContext(dst, md.Copy())
	}
	return dst
}

func validateAppSnapshotAnnotations(req *cubebox.RunCubeSandboxRequest) error {
	annotations := req.GetAnnotations()
	if annotations == nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat,
			"annotations are required for app snapshot")
	}

	createFlag, ok := annotations[constants.MasterAnnotationsAppSnapshotCreate]
	if !ok || createFlag != "true" {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat,
			fmt.Sprintf("annotation %s must be set to \"true\"", constants.MasterAnnotationsAppSnapshotCreate))
	}

	templateID, ok := annotations[constants.MasterAnnotationAppSnapshotTemplateID]
	if !ok || templateID == "" {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat,
			fmt.Sprintf("annotation %s is required and must not be empty", constants.MasterAnnotationAppSnapshotTemplateID))
	}

	return nil
}

// buildTemplateSnapshotCatalogEntry describes a template package built by
// AppSnapshot (template replicas, and shared JFS or cubestor templates and
// their variants). It records the manifest digests of the template's
// layered EROFS images from rootfs, captured from the sandbox before its
// memory was taken; every restore of the template requires the same images.
// A rootfs that was not captured is an error.
func buildTemplateSnapshotCatalogEntry(
	templateID, specDir string,
	layout snapshotWorkLayout,
	rootfsObject, memoryObject *storage.CowSnapshotObject,
	componentVersions map[string]string,
	envdHash string,
	rootfs sandboxRootfs,
) (*storage.SnapshotCatalogEntry, error) {
	rootfsDigests, err := rootfs.catalogDigests()
	if err != nil {
		return nil, err
	}
	return &storage.SnapshotCatalogEntry{
		SnapshotID:            templateID,
		InstanceType:          "cubebox",
		SpecDir:               specDir,
		SnapshotPath:          layout.Home,
		MetaDir:               layout.MetaDir,
		RootfsVol:             rootfsObject.Name,
		RootfsKind:            rootfsObject.Kind,
		MemoryVol:             memoryObject.Name,
		MemoryKind:            memoryObject.Kind,
		BuildRootfsVol:        storage.TemplateBuildRootfsName(templateID),
		BuildRootfsKind:       storage.CowKindVolume,
		RootfsSizeBytes:       rootfsObject.SizeBytes,
		RootfsManifestDigests: rootfsDigests,
		ComponentVersions:     componentVersions,
		EnvdInitHash:          envdHash,
		Kind:                  storage.CatalogKindTemplate,
	}, nil
}

func (s *service) getCubeboxSnapshotSpec(ctx context.Context, sandboxID string) (*CubeboxSnapshotSpec, error) {
	if s == nil || s.cubeboxMgr == nil || s.cubeboxMgr.cubeboxManger == nil {
		return nil, fmt.Errorf("cubebox manager is not initialized")
	}
	if s.cubeboxMgr.client == nil {
		return nil, fmt.Errorf("containerd client is not initialized")
	}

	cb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("failed to get cubebox from store: %w", err)
	}

	ns := cb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)

	container, err := s.cubeboxMgr.client.LoadContainer(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("failed to load container: %w", err)
	}

	info, err := container.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get container info: %w", err)
	}

	if info.Spec == nil {
		return nil, fmt.Errorf("container spec is nil")
	}

	specAny, err := typeurl.UnmarshalAny(info.Spec)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal container spec: %w", err)
	}

	type ociSpec struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}

	specBytes, err := json.Marshal(specAny)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal spec: %w", err)
	}

	var spec ociSpec
	if err := json.Unmarshal(specBytes, &spec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal spec to ociSpec: %w", err)
	}

	annotations := spec.Annotations
	if annotations == nil {
		return nil, fmt.Errorf("spec annotations are nil")
	}

	result := &CubeboxSnapshotSpec{
		Kernel:      annotations[constants.AnnotationsVMKernelPath],
		ContainerID: snapshotContainerIDFromAnnotations(annotations, sandboxID),
	}

	if vmmres, ok := annotations[constants.AnnotationsVMSpecKey]; ok && vmmres != "" {
		result.Resource = json.RawMessage(vmmres)
	}

	if disk, ok := annotations[constants.AnnotationsMountListKey]; ok && disk != "" {
		result.Disk = json.RawMessage(disk)
	}

	if pmem, ok := annotations[constants.AnnotationPmem]; ok && pmem != "" {
		result.Pmem = json.RawMessage(pmem)
	}

	return result, nil
}

// prepareAppSnapshotMemoryArtifact returns the memory volume the VMM dumps into
// and the capture type that matches it. It runs before Step 4 because the volume
// must exist before the freeze/capture transaction starts.
//
// AppSnapshot builds a template from a freshly cold-booted temporary sandbox:
// there is no prior memory restore base to overlay onto, so it always allocates
// a fresh empty memory volume and requests a full capture. Incremental capture
// is reserved for CommitSandbox/Pause where the running sandbox was restored
// from an existing snapshot whose memory image can be cloned.
func prepareAppSnapshotMemoryArtifact(
	ctx context.Context,
	stepLog *log.CubeWrapperLogEntry,
	backend, templateID string,
	memorySizeBytes uint64,
) (*storage.CowSnapshotObject, string, error) {
	memCtx := storage.WithCubestorVolumeType(ctx, storage.CubestorVolumeTypeTemplate)
	created, createErr := createMemoryVolumeFor(memCtx, backend, templateID, memorySizeBytes)
	if createErr != nil {
		return nil, "", createErr
	}
	stepLog.Infof("app snapshot memory: created empty volume %s/%s, snapshot type=%s",
		created.Name, created.Kind, snapshotTypeFull)
	return created, snapshotTypeFull, nil
}

// snapshotTypeFull asks the VM to capture every memory page
// (the historical default).
const snapshotTypeFull = "full"

// snapshotTypeSparseFull asks the VM to capture a standalone memory image
// without a base by scanning residency/backing data and skipping large
// zero holes on a freshly zero-initialized destination.
const snapshotTypeSparseFull = "sparse-full"

// snapshotTypeIncremental asks the VM to write only CoW anonymous pages
// into the destination memory file, leaving non-anonymous regions to whatever
// the destination file already contains (i.e. the reflink-cloned base).
const snapshotTypeIncremental = "incremental"

// snapshotTypeSoftDirty asks the VM to write only the pages dirtied
// since the previous soft-dirty snapshot (a true per-cycle delta) on top of
// the destination memory file. The destination MUST already contain a valid
// base image (the reflink-cloned previous snapshot's memory), otherwise pages
// untouched-since-last-clear would read back as zero on restore. Cubelet
// guarantees this precondition by reflink-cloning the binding base before
// invoking the shim; if the base cannot be resolved, the caller falls
// back to snapshotTypeSparseFull instead.
//
// The host kernel needs CONFIG_MEM_SOFT_DIRTY=y for soft-dirty to do
// anything useful; on kernels without it the hypervisor silently downgrades
// to the pagemap_anon (incremental) path, so this value is safe to send
// unconditionally.
const snapshotTypeSoftDirty = "soft-dirty"

// normalizeSnapshotType defaults to snapshotTypeFull when an empty value is
// supplied so callers that don't care (legacy code paths) keep producing full
// snapshots.
func normalizeSnapshotType(snapshotType string) string {
	switch strings.TrimSpace(strings.ToLower(snapshotType)) {
	case snapshotTypeSparseFull:
		return snapshotTypeSparseFull
	case snapshotTypeIncremental:
		return snapshotTypeIncremental
	case snapshotTypeSoftDirty:
		return snapshotTypeSoftDirty
	case "", snapshotTypeFull:
		return snapshotTypeFull
	default:
		return snapshotTypeFull
	}
}

// legacyCubeRuntimeSnapshotType unconditionally downgrades sparse-full to full
// on the legacy `cube-runtime snapshot` CLI path (without probing the binary
// version), keeping compatibility with older `cube-runtime` binaries that reject
// unknown `--snapshot-type` values. The coordinated shim RPC path passes
// `sparse-full` through directly.
func legacyCubeRuntimeSnapshotType(snapshotType string) string {
	normalized := normalizeSnapshotType(snapshotType)
	if normalized == snapshotTypeSparseFull {
		return snapshotTypeFull
	}
	return normalized
}

// buildCubeRuntimeSnapshotArgs is split out from executeCubeRuntimeSnapshot
// so tests can assert on the exact argv that will be passed to cube-runtime
// without touching exec or the filesystem.
func buildCubeRuntimeSnapshotArgs(sandboxID string, spec *CubeboxSnapshotSpec, snapshotPath, memoryVol, snapshotType string) []string {
	args := []string{
		"snapshot",
		"--app-snapshot",
		"--vm-id", sandboxID,
		"--path", snapshotPath,
		"--force",
		"--snapshot-type", legacyCubeRuntimeSnapshotType(snapshotType),
	}
	if spec != nil {
		if len(spec.Resource) > 0 {
			args = append(args, "--resource", string(spec.Resource))
		}
		if len(spec.Disk) > 0 {
			args = append(args, "--disk", string(spec.Disk))
		}
		if len(spec.Pmem) > 0 {
			args = append(args, "--pmem", string(spec.Pmem))
		}
		if spec.Kernel != "" {
			args = append(args, "--kernel", spec.Kernel)
		}
		if spec.ContainerID != "" {
			args = append(args, "--container-id", spec.ContainerID)
		}
	}
	if memoryVol != "" {
		args = append(args, "--memory-vol", snapshotMemoryVolURL(memoryVol))
	}
	return args
}

func (s *service) executeCubeRuntimeSnapshot(ctx context.Context, sandboxID string, spec *CubeboxSnapshotSpec, snapshotPath, memoryVol, snapshotType string) error {
	snapshotType = legacyCubeRuntimeSnapshotType(snapshotType)
	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"sandboxID":    sandboxID,
		"snapshotPath": snapshotPath,
		"snapshotType": snapshotType,
	})

	args := buildCubeRuntimeSnapshotArgs(sandboxID, spec, snapshotPath, memoryVol, snapshotType)

	runtimePath, err := s.resolveCubeRuntimePath(ctx, sandboxID)
	if err != nil {
		return err
	}
	stepLog.Infof("Executing: %s %v", runtimePath, args)

	cmd := exec.CommandContext(ctx, runtimePath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		stepLog.Errorf("cube-runtime snapshot failed: %v, output: %s", err, string(output))
		return fmt.Errorf("cube-runtime snapshot failed: %w, output: %s", err, string(output))
	}

	stepLog.Infof("cube-runtime snapshot output: %s", string(output))
	return nil
}

// resolveCubeRuntimePath picks cube-runtime matching the sandbox shim version,
// or DefaultCubeRuntimePath when none is pinned.
func (s *service) resolveCubeRuntimePath(ctx context.Context, sandboxID string) (string, error) {
	cb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil || cb == nil {
		if pathExists(DefaultCubeRuntimePath) {
			return DefaultCubeRuntimePath, nil
		}
		return "", fmt.Errorf("cube-runtime not found at %s (sandbox %s lookup failed: %v)", DefaultCubeRuntimePath, sandboxID, err)
	}

	if path := cubeRuntimeBesideShimPath(cb); path != "" {
		return path, nil
	}

	// Read the pinned version through the same resolver the snapshot path
	// selection uses, so the gate and the runtime we exec can never disagree
	// about which shim is in play.
	shimVer, _ := pinnedShimVersion(cb)
	if shimVer != "" {
		candidate := templatetypes.VersionedLocalPath(
			templatetypes.DefaultVersionedBaseDir,
			templatetypes.CubeComponentCubeShim,
			shimVer,
			templatetypes.RelativePathCubeRuntime,
		)
		if pathExists(candidate) {
			return candidate, nil
		}
		return "", fmt.Errorf("cube-runtime missing for shim version %s at %s", shimVer, candidate)
	}

	if pathExists(DefaultCubeRuntimePath) {
		return DefaultCubeRuntimePath, nil
	}
	return "", fmt.Errorf("cube-runtime not found at %s", DefaultCubeRuntimePath)
}

func cubeRuntimeBesideShimPath(cb *cubeboxstore.CubeBox) string {
	if cb == nil || cb.LocalRunTemplate == nil || cb.LocalRunTemplate.Componts == nil {
		return ""
	}
	shim, ok := cb.LocalRunTemplate.Componts[templatetypes.CubeComponentCubeShim]
	if !ok {
		return ""
	}
	shimPath := strings.TrimSpace(shim.Component.Path)
	if shimPath == "" || !strings.HasPrefix(shimPath, "/") {
		return ""
	}
	candidate := filepath.Join(filepath.Dir(shimPath), "cube-runtime")
	if pathExists(candidate) {
		return candidate
	}
	return ""
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func snapshotContainerIDFromAnnotations(annotations map[string]string, sandboxID string) string {
	if len(annotations) == 0 {
		return strings.TrimSpace(sandboxID)
	}
	if value := strings.TrimSpace(annotations[constants.AnnotationAppSnapshotContainerID]); value != "" {
		return value
	}
	return strings.TrimSpace(sandboxID)
}

func snapshotMemorySizeBytes(memoryMiB int) uint64 {
	if memoryMiB <= 0 {
		return 0
	}
	const mib = 1024 * 1024
	size := uint64(memoryMiB) * mib
	return alignUp(size, mib)
}

func validateSnapshotMemoryObject(memoryObject *storage.CowSnapshotObject, requestedSizeBytes uint64) error {
	if memoryObject == nil {
		return fmt.Errorf("template memory volume is nil")
	}
	if memoryObject.DevPath == "" {
		return fmt.Errorf("template memory volume %s has empty dev path", memoryObject.Name)
	}
	if requestedSizeBytes > 0 && memoryObject.SizeBytes < requestedSizeBytes {
		return fmt.Errorf("template memory volume %s size %d is smaller than requested %d", memoryObject.Name, memoryObject.SizeBytes, requestedSizeBytes)
	}
	return nil
}

func snapshotMemoryVolURL(memoryVol string) string {
	if strings.Contains(memoryVol, "://") {
		return memoryVol
	}
	return "file://" + memoryVol
}

func alignUp(value, alignment uint64) uint64 {
	if alignment == 0 || value%alignment == 0 {
		return value
	}
	return value + alignment - value%alignment
}

func cleanupCowSnapshotObjects(ctx context.Context, stepLog *log.CubeWrapperLogEntry, memoryObject, rootfsObject *storage.CowSnapshotObject) bool {
	return cleanupCowSnapshotObjectsOn(ctx, stepLog, "", memoryObject, rootfsObject)
}

// publishTemplateMemoryObject merges a finished template's memory image into the
// shared store. Backends without a shared layer (xfs) are a no-op.
//
// Only template construction calls this: it is the one path whose artifact has
// no background publisher, and whose memory must be readable from every node.
func publishTemplateMemoryObject(ctx context.Context, stepLog *log.CubeWrapperLogEntry, backend string, memoryObject *storage.CowSnapshotObject) error {
	if memoryObject == nil || strings.TrimSpace(memoryObject.Name) == "" {
		return nil
	}
	return storage.PublishTemplateMemoryFor(ctx, backend, memoryObject.Name)
}

func cleanupCowSnapshotObjectsOn(ctx context.Context, stepLog *log.CubeWrapperLogEntry, backend string, memoryObject, rootfsObject *storage.CowSnapshotObject) bool {
	memOK := cleanupCowSnapshotObjectOn(ctx, stepLog, backend, "memory volume", memoryObject)
	rootOK := cleanupCowSnapshotObjectOn(ctx, stepLog, backend, "rootfs snapshot", rootfsObject)
	return memOK && rootOK
}

// cleanupCowSnapshotObjectOn deletes one CoW object. Returns false when the
// delete was attempted and failed (callers that need a GC handle should keep
// naming the object). Nil / empty objects count as success (nothing to do).
func cleanupCowSnapshotObjectOn(ctx context.Context, stepLog *log.CubeWrapperLogEntry, backend, objectLabel string, object *storage.CowSnapshotObject) bool {
	if object == nil || object.Name == "" {
		return true
	}
	var cleanupErr error
	if strings.TrimSpace(backend) == "" {
		cleanupErr = storage.DeleteObject(ctx, object.Name, object.Kind)
	} else {
		cleanupErr = storage.DeleteObjectFor(ctx, backend, object.Name, object.Kind)
	}
	if cleanupErr != nil {
		stepLog.Warnf("failed to cleanup %s %s: %v", objectLabel, object.Name, cleanupErr)
		return false
	}
	return true
}

func deactivateCowSnapshotObjects(ctx context.Context, stepLog *log.CubeWrapperLogEntry, memoryObject, rootfsObject *storage.CowSnapshotObject) error {
	return deactivateCowSnapshotObjectsOn(ctx, stepLog, "", memoryObject, rootfsObject)
}

func deactivateCowSnapshotObjectsOn(ctx context.Context, stepLog *log.CubeWrapperLogEntry, backend string, memoryObject, rootfsObject *storage.CowSnapshotObject) error {
	// Reflink objects are ordinary files and have no activation lifecycle.
	// They were just created successfully, so calling Deactivate would only
	// revalidate each file.
	if cow.IsReflinkBackend(backend) {
		return nil
	}
	if err := deactivateCowSnapshotObjectOn(ctx, stepLog, backend, "rootfs snapshot", rootfsObject); err != nil {
		return err
	}
	return deactivateCowSnapshotObjectOn(ctx, stepLog, backend, "memory volume", memoryObject)
}

func deactivateCowSnapshotObjectOn(ctx context.Context, stepLog *log.CubeWrapperLogEntry, backend, objectLabel string, object *storage.CowSnapshotObject) error {
	if object == nil || object.Name == "" {
		return nil
	}
	var err error
	if strings.TrimSpace(backend) == "" {
		err = storage.DeactivateObject(ctx, object.Name, object.Kind)
	} else {
		err = storage.DeactivateObjectFor(ctx, backend, object.Name, object.Kind)
	}
	if err != nil {
		return fmt.Errorf("deactivate %s %s: %w", objectLabel, object.Name, err)
	}
	stepLog.Infof("deactivated %s %s", objectLabel, object.Name)
	return nil
}
