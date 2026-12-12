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
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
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
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func (s *service) CommitSandbox(ctx context.Context, req *cubebox.CommitSandboxRequest) (*cubebox.CommitSandboxResponse, error) {
	rsp := &cubebox.CommitSandboxResponse{
		RequestID:  req.GetRequestID(),
		SandboxID:  req.GetSandboxID(),
		TemplateID: strings.TrimSpace(req.GetTemplateID()),
		Ret:        &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.SpanTemplateCommit,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
			attribute.String(telemetry.AttrTemplateID, rsp.TemplateID),
		))
	// Defer before recovery so it records the recovered response code.
	defer func() {
		telemetry.EndWithCode(span, int(rsp.GetRet().GetRetCode()))
	}()

	var phaseSpan trace.Span
	endPhase := func() {
		if phaseSpan != nil {
			telemetry.EndWithCode(phaseSpan, int(rsp.GetRet().GetRetCode()))
			phaseSpan = nil
		}
	}
	startPhase := func(name string, attrs ...attribute.KeyValue) context.Context {
		endPhase()
		phaseCtx, active := telemetry.StartIfTraced(ctx, name, trace.WithAttributes(attrs...))
		phaseSpan = active
		return phaseCtx
	}
	defer endPhase()

	if rsp.TemplateID == "" {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "templateID is required"
		return rsp, nil
	}
	if err := pathutil.ValidateSafeID(rsp.TemplateID); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid templateID: %v", err)
		return rsp, nil
	}
	if rsp.SandboxID == "" {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "sandboxID is required"
		return rsp, nil
	}
	defer s.holdProbes(rsp.SandboxID)()

	rt := &CubeLog.RequestTrace{
		Action:       "CommitSandbox",
		RequestID:    req.GetRequestID(),
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       s.engine.ID(),
		CalleeAction: "CommitSandbox",
	}
	ctx = CubeLog.WithRequestTrace(ctx, rt)
	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"step":       "commitSandbox",
		"templateID": rsp.TemplateID,
		"sandboxID":  rsp.SandboxID,
	})

	defer recov.HandleCrash(func(panicError interface{}) {
		stepLog.Fatalf("CommitSandbox panic info:%s, stack:%s", panicError, string(debug.Stack()))
		rsp.Ret.RetMsg = string(debug.Stack())
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	})

	if !storage.IsCowBackend() {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = "CommitSandbox requires storage_backend=cubecow"
		return rsp, nil
	}
	backend, err := resolveRequestStorageBackend(req.GetBackend())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	stepLog = stepLog.WithFields(CubeLog.Fields{"backend": backend})
	span.SetAttributes(attribute.String(telemetry.AttrBackend, backend))

	startPhase(telemetry.SpanTemplateCommitLock, attribute.String(telemetry.AttrSandboxID, rsp.SandboxID))
	unlock := s.sandboxLifecycleLocks.Lock(rsp.SandboxID)
	defer unlock()
	prepareCtx := startPhase(telemetry.SpanTemplateCommitPrepare,
		attribute.String(telemetry.AttrSandboxID, rsp.SandboxID),
		attribute.String(telemetry.AttrTemplateID, rsp.TemplateID),
	)

	cb, err := s.cubeboxMgr.cubeboxManger.Get(prepareCtx, rsp.SandboxID)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("sandbox is not found: %v", err)
		return rsp, nil
	}
	rootVolumeName, err := validateCommitSandboxTarget(cb)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	// A restore of the snapshot requires the very rootfs bytes its memory is
	// captured on: the catalog carries the manifest digests of the layered
	// EROFS template images. Capture them before anything is frozen.
	rootfs, err := captureSandboxRootfs(cb)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("failed to read rootfs manifest digests for snapshot: %v", err)
		return rsp, nil
	}

	spec, err := s.getCubeboxSnapshotSpec(prepareCtx, rsp.SandboxID)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to get cubebox spec: %v", err)
		return rsp, nil
	}

	var resourceSpec ResourceSpec
	if err := json.Unmarshal(spec.Resource, &resourceSpec); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to parse resource spec: %v", err)
		return rsp, nil
	}
	if resourceSpec.CPU <= 0 || resourceSpec.Memory <= 0 {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid resource spec: cpu=%d, memory=%d", resourceSpec.CPU, resourceSpec.Memory)
		return rsp, nil
	}

	specDir := fmt.Sprintf("%dC%dM", resourceSpec.CPU, resourceSpec.Memory)
	layout, err := prepareSnapshotWorkLayout(backend, storage.SnapshotKindNormal, rsp.TemplateID, req.GetSnapshotDir(), specDir)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid snapshot path: %v", err)
		return rsp, nil
	}
	snapshotPath := layout.Home
	ctx, releaseMetadataWrite, err := storage.BeginS3PackageWrite(ctx, backend, rsp.TemplateID)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	defer releaseMetadataWrite()
	rsp.SnapshotPath = snapshotPath
	memorySizeBytes := snapshotMemorySizeBytes(resourceSpec.Memory)

	mode, err := parseCommitSnapshotMode(req.GetSnapshotMode())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	rsp.SnapshotMode = mode.String()
	if err := validateFilesystemOnlyCapture(cb, mode); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	shimCapability := s.resolveSandboxShimCapabilities(prepareCtx, cb)

	// Refuse fs-only up front only on a positive cannot (see fsOnlyRefusal).
	guestCapability := s.resolveSandboxGuestCapabilities(prepareCtx, cb)
	if refusal := fsOnlyRefusal(shimCapability, guestCapability, mode); refusal != "" {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fsOnlyRefusalMessage(refusal, shimCapability, guestCapability)
		return rsp, nil
	}

	sourceRootfs, err := storage.GetSandboxRootfsFor(prepareCtx, backend, rsp.SandboxID, rootVolumeName)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("failed to resolve sandbox rootfs: %v", err)
		return rsp, nil
	}
	if mode.IsFsOnly() && strings.TrimSpace(sourceRootfs.DevPath) == "" {
		// The shim resolves the guest mount point from the host disk path in
		// the sandbox disk annotation. Without one there is no filesystem to
		// freeze, and guessing "the first disk" would freeze the wrong volume.
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("%s: rootfs %s has no host device path",
			snapshotmode.ErrFilesystemOnlyRootfsUnsupported, sourceRootfs.Name)
		return rsp, nil
	}
	// Reject existing packages before preparing writable memory or metadata.
	if err := checkCommitSnapshotDestination(prepareCtx, backend, rsp.TemplateID, storage.InspectObjectsFor); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		if errors.Is(err, storage.ErrCowObjectAlreadyExists) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		}
		rsp.Ret.RetMsg = fmt.Sprintf("snapshot destination unavailable: %v", err)
		return rsp, nil
	}
	var rootfsObject *storage.CowSnapshotObject
	cleanupPreparedLayout := func() {
		layout.releaseMetadata(ctx)
		layout.discardTmpDir()
	}

	// Memory preparation and package layout creation are independent. Prepare
	// them together so JFS metadata latency does not serialize the snapshot
	// critical path.
	layout.discardTmpDir()
	layoutReady := make(chan error, 1)
	go func() {
		layoutReady <- layout.prepareWork(ctx)
	}()

	// Resolve / build the physical payload. A filesystem-only snapshot has no
	// memory artifact at all; a full snapshot clones an incremental base when
	// the sandbox's memory lineage allows it and falls back to a full capture
	// otherwise.
	payload, snapshotTypeForCmd, err := prepareCommitPayload(
		prepareCtx, stepLog, cb, rsp.TemplateID, memorySizeBytes, backend, mode,
	)
	layoutErr := <-layoutReady
	if err != nil {
		cleanupPreparedLayout()
		cleanupCowSnapshotObjectsOn(ctx, stepLog, backend, payload.memory, rootfsObject)
		if errors.Is(err, storage.ErrCowObjectAlreadyExists) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = fmt.Sprintf("template memory object already exists: %v", err)
			return rsp, nil
		}
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to prepare memory artifact for snapshot: %v", err)
		return rsp, nil
	}
	if err := validateCommitPayload(payload, mode); err != nil {
		cleanupPreparedLayout()
		cleanupCowSnapshotObjectsOn(ctx, stepLog, backend, payload.memory, rootfsObject)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}

	frozenCtx, frozenCancel := detachedSnapshotWorkContext(ctx)
	defer frozenCancel()
	cleanupArtifactsOn := func(c context.Context) {
		layout.releaseMetadata(c)
		layout.discardTmpDir()
		cleanupCowSnapshotObjectsOn(c, stepLog, backend, payload.memory, rootfsObject)
	}
	cleanupArtifacts := func() {
		cleanupCtx, cleanupCancel := detachedSnapshotWorkContext(ctx)
		defer cleanupCancel()
		cleanupArtifactsOn(cleanupCtx)
	}

	if layoutErr != nil {
		cleanupArtifacts()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to create snapshot dir: %v", layoutErr)
		return rsp, nil
	}
	// CommitSandbox snapshots a running sandbox whose memory artifact has
	// just been prepared above. snapshotTypeForCmd carries the right type
	// for the path we took: soft-dirty or incremental when reflink-cloning
	// a base, or sparse-full when degrading because no base could be
	// resolved. AppSnapshot keeps using the default full type via its own
	// call site.
	stepLog = stepLog.WithFields(CubeLog.Fields{"snapshotType": snapshotTypeForCmd, "snapshotMode": mode})
	span.SetAttributes(attribute.String(telemetry.AttrSnapshotType, snapshotTypeForCmd))
	endPhase()
	var bindingErr error
	var snapshotErr, rootfsErr, resumeErr error
	phaseAttrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrSandboxID, rsp.SandboxID),
		attribute.String(telemetry.AttrTemplateID, rsp.TemplateID),
	}
	captureAttrs := append(phaseAttrs, attribute.String(telemetry.AttrSnapshotType, snapshotTypeForCmd))

	// The legacy sequence: commit rootfs first, then capture memory, which is
	// v0.7.1 behaviour for this entry point and deliberately differs from
	// AppSnapshot's order. Used both as the ordinary path for a shim below the
	// coordinated boundary and as the one-shot retry described below.
	runLegacy := func() (snapshotErr, rootfsErr error) {
		if !payload.HasMemory() {
			// The legacy path captures memory unconditionally. Refusing here
			// is the last line of defence against recording an fs-only
			// artifact that actually contains memory.
			return errFilesystemOnlyNeedsCoordinatedShim, nil
		}
		rootfsErr, snapshotErr = runLegacySnapshot(
			func() (err error) {
				rootfsCtx, span := telemetry.StartIfTraced(frozenCtx, telemetry.SpanTemplateCommitRootfs,
					trace.WithAttributes(phaseAttrs...))
				defer endCommitPhase(span, &err)
				rootfsObject, err = storage.CommitRootfsFor(rootfsCtx, backend, sourceRootfs, rsp.TemplateID)
				return err
			},
			func() (err error) {
				captureCtx, span := telemetry.StartIfTraced(frozenCtx, telemetry.SpanTemplateCommitCapture,
					trace.WithAttributes(captureAttrs...))
				defer endCommitPhase(span, &err)
				return captureLegacyCommitMemory(cb, rsp.TemplateID, func() error {
					// Legacy cube-runtime clears soft-dirty state as soon as
					// memory capture succeeds. Durably invalidate the old
					// baseline before starting so metadata-fixup failures
					// force the next commit to take a full snapshot.
					bindingErr = persistRuntimeSnapshotBinding(
						captureCtx, s.cubeboxMgr.cubeboxManger, cb, "",
					)
					return bindingErr
				}, func() error {
					return s.captureLegacyMemory(
						captureCtx, cb, rsp.SandboxID, spec, layout.MetaWork, payload.MemoryDevPath(), snapshotTypeForCmd,
					)
				})
			},
		)
		return snapshotErr, rootfsErr
	}

	memoryDeactivateStarted := false
	// How the rootfs ends up being committed decides whether a cross-node cold
	// boot may trust it; it is recorded on the artifact and in the response.
	capture := snapshotmode.CaptureLive
	if useCoordinatedSnapshotPath(shimCapability, mode) {
		recordShimCapabilityDecision(decisionCoordinatedCapture, shimCapability)
		capture = snapshotmode.CaptureForMode(mode)
		captureStarted := false
		var freezeLease *snapshotFreezeLease
		snapshotErr, rootfsErr, resumeErr = runSnapshotWithRootfs(func() (err error) {
			captureCtx, captureSpan := telemetry.StartIfTraced(frozenCtx, telemetry.SpanTemplateCommitCapture,
				trace.WithAttributes(captureAttrs...))
			defer endCommitPhase(captureSpan, &err)
			// A filesystem-only capture only reads the rootfs: it must not
			// touch the memory lineage, because it cannot become the base of
			// the next incremental commit.
			var previousLineage *cubeboxstore.MemoryLineage
			if payload.HasMemory() {
				// Invalidate only once memory capture is about to start.
				previousLineage = cb.MemoryLineageCopy()
				bindingErr = persistRuntimeSnapshotBinding(
					captureCtx, s.cubeboxMgr.cubeboxManger, cb, "",
				)
				if bindingErr != nil {
					return bindingErr
				}
			}
			captureStarted = true
			captureErr := s.captureSnapshotWithShim(
				captureCtx, cb, rsp.TemplateID, layout.MetaWork,
				payload.MemoryDevPath(), snapshotTypeForCmd, sourceRootfs.DevPath, mode,
			)
			if captureErr == nil {
				// A cold boot mounts what the package names, so the package must
				// name the layer this sandbox actually uses -- see
				// recordSnapshotPackage for why it cannot be derived.
				captureErr = recordSnapshotPackage(layout.MetaWork, effectiveSandboxWritableLayer(cb), capture)
			}
			if shimRejectsCapture(captureErr, shimCapability) {
				captureStarted = false
				// A mislabeled shim rejected the action before touching the VM,
				// so its previous incremental baseline is still valid.
				if payload.HasMemory() {
					cb.RestoreMemoryLineage(previousLineage)
					if restoreErr := s.cubeboxMgr.cubeboxManger.SyncByID(captureCtx, cb.ID); restoreErr != nil {
						cb.ClearRuntimeBase()
						return fmt.Errorf("%w; failed to restore runtime snapshot binding: %v", snapshotCaptureError(captureErr, shimCapability), restoreErr)
					}
				}
			}
			if captureErr == nil {
				freezeLease = s.startSnapshotLeaseRenewal(frozenCtx, cb, rsp.TemplateID, frozenCancel)
			}
			return snapshotCaptureError(captureErr, shimCapability)
		}, func() (err error) {
			rootfsCtx, rootfsSpan := telemetry.StartIfTraced(frozenCtx, telemetry.SpanTemplateCommitRootfs,
				trace.WithAttributes(phaseAttrs...))
			defer endCommitPhase(rootfsSpan, &err)
			type rootfsCommitResult struct {
				object *storage.CowSnapshotObject
				err    error
			}
			rootfsReady := make(chan rootfsCommitResult, 1)
			go func() {
				object, commitErr := storage.CommitRootfsFor(rootfsCtx, backend, sourceRootfs, rsp.TemplateID)
				rootfsReady <- rootfsCommitResult{object: object, err: commitErr}
			}()

			var memoryFlushErr error
			if storage.IsCubestorBackend(backend) && payload.memory != nil && payload.memory.Name != "" {
				memoryDeactivateStarted = true
				memoryFlushErr = storage.FlushObjectCacheFor(
					frozenCtx, backend, payload.memory.Name, payload.memory.Kind,
				)
			}
			rootfsResult := <-rootfsReady
			rootfsObject, err = rootfsResult.object, rootfsResult.err
			if err != nil || memoryFlushErr != nil {
				return errors.Join(err, memoryFlushErr)
			}
			return frozenCtx.Err()
		}, func() (err error) {
			var leaseErr error
			if freezeLease != nil {
				leaseErr = freezeLease.Stop()
			}
			if !captureStarted {
				return leaseErr
			}
			resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotResumeTimeout)
			defer cancel()
			resumeSpanCtx, span := telemetry.StartIfTraced(resumeCtx, telemetry.SpanTemplateCommitResume,
				trace.WithAttributes(
					attribute.String(telemetry.AttrSandboxID, rsp.SandboxID),
					attribute.String(telemetry.AttrTemplateID, rsp.TemplateID),
				))
			defer endCommitPhase(span, &err)
			err = errors.Join(leaseErr, s.resumeSnapshotWithShim(resumeSpanCtx, cb, rsp.TemplateID))
			return err
		})
		// The declaration was wrong for this shim: it rejected the action before
		// freezing the VM, so the transaction can be redone on the legacy path,
		// which keeps this entry point's rootfs-then-memory order. Retries happen once.
		if shouldRetryWithLegacy(snapshotErr, rootfsErr, mode, shimCapability) {
			logShimDegradedToLegacy(stepLog, shimCapability)
			capture = snapshotmode.CaptureLive
			snapshotErr, rootfsErr = runLegacy()
		}
	} else {
		_ = capturePathDecision(stepLog, shimCapability)
		snapshotErr, rootfsErr = runLegacy()
	}
	if snapshotErr != nil {
		if resumeErr != nil {
			stepLog.Warnf("best-effort resume after snapshot failure failed: %v", resumeErr)
		}
		cleanupArtifacts()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		fsOnlyUnsupported := filesystemOnlyUnsupportedMessage(snapshotErr, shimCapability, mode)
		if fsOnlyUnsupported != "" || errors.Is(snapshotErr, errSnapshotShimIncompatible) || filesystemOnlyPrecondition(snapshotErr) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		}
		if bindingErr != nil {
			rsp.Ret.RetMsg = fmt.Sprintf("failed to persist runtime snapshot binding: %v", bindingErr)
		} else if fsOnlyUnsupported != "" {
			rsp.Ret.RetMsg = fsOnlyUnsupported
		} else {
			rsp.Ret.RetMsg = fmt.Sprintf("failed to capture sandbox snapshot: %v", snapshotErr)
		}
		return rsp, nil
	}

	if rootfsErr != nil {
		cleanupArtifacts()
		if errors.Is(rootfsErr, storage.ErrCowObjectAlreadyExists) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		} else {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		}
		rsp.Ret.RetMsg = fmt.Sprintf("failed to create rootfs snapshot: %v", rootfsErr)
		if resumeErr != nil {
			rsp.Ret.RetMsg += fmt.Sprintf("; additionally failed to resume sandbox: %v", resumeErr)
		}
		return rsp, nil
	}
	if resumeErr != nil {
		cleanupArtifacts()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to resume sandbox after snapshot: %v", resumeErr)
		return rsp, nil
	}
	rsp.RootfsCapture = capture.String()
	publishPhaseCtx := startPhase(telemetry.SpanTemplateCommitPublish,
		attribute.String(telemetry.AttrSandboxID, rsp.SandboxID),
		attribute.String(telemetry.AttrTemplateID, rsp.TemplateID),
	)
	markPublishIncomplete := func() {
		if phaseSpan != nil {
			phaseSpan.SetStatus(codes.Error, "publish incomplete")
		}
	}
	// Do not write memory.dev — restore uses catalog vol name + ResolveDevPath.
	if err := storage.ValidateStagedPackage(backend, layout.MetaWork, payload.HasMemory()); err != nil {
		cleanupArtifacts()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("invalid snapshot metadata: %v", err)
		return rsp, nil
	}
	// Finalize snapshot volumes before returning. Cubestor keeps the captured
	// memory device attached for warm local snapshot starts, and only pushes
	// dirty block-device pages down to cubestord via flush --light; the
	// background publisher fsyncs and merges to shared.
	//
	// The VMM does not fsync the memory device after dumping dirty pages, so
	// without flush --light the daemon may not have received all captured bytes
	// before the background publisher reads the local overlay file.
	memoryToDeactivate := payload.memory
	if storage.IsCubestorBackend(backend) && payload.memory != nil && payload.memory.Name != "" {
		if !memoryDeactivateStarted {
			if err := storage.FlushObjectCacheFor(publishPhaseCtx, backend, payload.memory.Name, payload.memory.Kind); err != nil {
				cleanupArtifacts()
				rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
				rsp.Ret.RetMsg = fmt.Sprintf("failed to flush snapshot memory cache: %v", err)
				return rsp, nil
			}
		}
		memoryToDeactivate = nil
	}
	if err := deactivateCowSnapshotObjectsOn(publishPhaseCtx, stepLog, backend, memoryToDeactivate, rootfsObject); err != nil {
		cleanupArtifacts()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to deactivate snapshot objects: %v", err)
		return rsp, nil
	}
	if err := layout.publish(); err != nil {
		cleanupArtifacts()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to move snapshot: %v", err)
		return rsp, nil
	}
	if err := storage.EnsureShimSpecDirLink(layout.Home, specDir); err != nil {
		cleanupArtifacts()
		_ = os.RemoveAll(snapshotPath) // NOCC:Path Traversal()
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to expose shim spec dir: %v", err)
		return rsp, nil
	}
	rsp.RootfsVol = rootfsObject.Name
	rsp.MemoryVol = payload.MemoryVol()
	rsp.RootfsKind = rootfsObject.Kind
	rsp.MemoryKind = payload.MemoryKind()
	rsp.RootfsDev = rootfsObject.DevPath
	rsp.MemoryDev = payload.MemoryDevPath()
	rsp.RootfsSizeBytes = rootfsObject.SizeBytes
	// Capture first so the Commit RPC response matches catalog ComponentVersions
	// (pinned sandbox versions), not whatever is currently in the live toolbox.
	CaptureForCubeBox(cb)
	versions := guestEnvironmentVersionsFromCubeBox(cb)
	rsp.GuestImageVersion = versions.GuestImage
	rsp.AgentVersion = versions.Agent
	rsp.KernelVersion = versions.Kernel
	rsp.ShimVersion = versions.Shim
	// The template's envd version is propagated on Create and retained in the
	// CubeBox annotations. Reuse it here instead of synchronously entering the
	// guest after every snapshot; legacy templates without the annotation keep
	// the previous best-effort behavior of returning an empty version.
	rsp.EnvdVersion = envdVersionFromCubeBox(cb)
	catalog, catalogErr := buildRuntimeSnapshotCatalogEntry(
		cb, backend, rsp.TemplateID, specDir, layout, rootfsObject, payload, rootfs,
	)
	if catalogErr == nil {
		catalogErr = storage.WriteSnapshotCatalogFor(backend, catalog)
	}
	if catalogErr != nil {
		// A snapshot on layered EROFS images cannot be restored without the
		// digests its catalog carries.
		if backend == cow.BackendCubestor || rootfs.needsCatalog() {
			cleanupArtifacts()
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = fmt.Sprintf("failed to persist %s snapshot catalog: %v", backend, catalogErr)
			return rsp, nil
		}
		// Catalog write failures do not invalidate the snapshot: master will
		// still receive the physical references in the response and rollback
		// path keeps the legacy fallback. Log loudly so operators notice
		// drift between master and cubelet local view.
		stepLog.Warnf("failed to persist snapshot catalog for %s: %v", rsp.TemplateID, catalogErr)
		markPublishIncomplete()
	}
	// Post-publish packaging: no-op on XFS/JFS, seal on S3.
	if err := finalizePublishedPackage(
		publishPhaseCtx, stepLog, backend, rsp.TemplateID, snapshotPath, catalogErr == nil,
		cleanupArtifactsOn, markPublishIncomplete,
	); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	raw := uploadRemoteUUIDs(publishPhaseCtx, backend, rsp.TemplateID)
	if raw != "" {
		rsp.RemoteUuids = raw
	}
	if s3ExportIncomplete(backend, raw) {
		stepLog.Warnf("s3 package export produced no remote uuids for %s", rsp.TemplateID)
		markPublishIncomplete()
	}
	// Publish the completed package and component versions together. On a
	// sync failure the baseline remains invalid, so future commits degrade
	// safely. The completed snapshot still succeeds and remains managed by
	// Master; publishing the incremental baseline is only an optimization.
	publishCtx, publishCancel := context.WithTimeout(context.WithoutCancel(publishPhaseCtx), snapshotResumeTimeout)
	defer publishCancel()
	if payload.HasMemory() {
		if err := persistRuntimeSnapshotBinding(publishCtx, s.cubeboxMgr.cubeboxManger, cb, rsp.TemplateID); err != nil {
			stepLog.Warnf("snapshot %s completed but baseline/component version sync failed; future commits will use a safe fallback: %v", rsp.TemplateID, err)
			markPublishIncomplete()
		}
	}
	stepLog.Infof("CommitSandbox completed successfully: snapshotPath=%s", snapshotPath)
	return rsp, nil
}

// validateFilesystemOnlyCapture rejects sandbox shapes that a filesystem-only
// artifact cannot represent faithfully: a package records exactly one overlay
// upper directory, so a sandbox with more than one container cannot be captured
// without containers seeing each other's files.
func validateFilesystemOnlyCapture(cb *cubeboxstore.CubeBox, mode snapshotmode.Mode) error {
	if !mode.IsFsOnly() || cb == nil {
		return nil
	}
	if n := len(cb.AllContainers()); n > 1 {
		return fmt.Errorf("%s: sandbox has %d containers; filesystem-only snapshots support one",
			snapshotmode.ErrFilesystemOnlyMultiContainer, n)
	}
	return nil
}

// Re-panic after marking the phase so the existing recovery handles the response.
func endCommitPhase(span trace.Span, errp *error) {
	if r := recover(); r != nil {
		telemetry.End(span, errors.New("commit phase panicked"))
		panic(r)
	}
	telemetry.End(span, *errp)
}

func s3ExportIncomplete(backend, raw string) bool {
	normalized, err := cow.NormalizeBackend(backend)
	return err == nil && normalized == cow.BackendS3 && strings.TrimSpace(raw) == ""
}

// buildRuntimeSnapshotCatalogEntry describes a runtime snapshot package
// produced by CommitSandbox. It records the manifest digests of the
// sandbox's layered EROFS template images from rootfs, captured before the
// snapshot; every restore of the snapshot requires the same images. A rootfs
// that was not captured is an error.
func buildRuntimeSnapshotCatalogEntry(
	cb *cubeboxstore.CubeBox,
	backend, snapshotID, specDir string,
	layout snapshotWorkLayout,
	rootfsObject *storage.CowSnapshotObject,
	payload snapshotPayload,
	rootfs sandboxRootfs,
) (*storage.SnapshotCatalogEntry, error) {
	rootfsDigests, err := rootfs.catalogDigests()
	if err != nil {
		return nil, err
	}
	return &storage.SnapshotCatalogEntry{
		SnapshotID:            snapshotID,
		InstanceType:          "cubebox",
		SpecDir:               specDir,
		SnapshotPath:          layout.Home,
		MetaDir:               layout.MetaDir,
		RootfsVol:             rootfsObject.Name,
		RootfsKind:            rootfsObject.Kind,
		MemoryVol:             payload.MemoryVol(),
		MemoryKind:            payload.MemoryKind(),
		RootfsSizeBytes:       rootfsObject.SizeBytes,
		RootfsManifestDigests: rootfsDigests,
		ComponentVersions:     cloneStringMap(cb.ComponentVersions),
		Kind:                  storage.CatalogKindRuntimeSnapshot,
		EnvdInitHash:          runtimeSnapshotEnvdInitHash(cb, payload.HasMemory()),
		Backend:               backend,
	}, nil
}

func validateCommitSandboxTarget(cb *cubeboxstore.CubeBox) (string, error) {
	return validateSnapshotSandboxTarget(cb, true /* validateHostDeps */)
}

// validatePauseSandboxTarget is the Pause/CoW gate: running + writable rootfs.
// Unlike CommitSandbox, host-mount / host_dir / sandbox_path / plugin_volume
// binds are allowed — Cubelet re-binds the same host path on Resume (same sandboxID).
func validatePauseSandboxTarget(cb *cubeboxstore.CubeBox) (string, error) {
	return validateSnapshotSandboxTarget(cb, false /* validateHostDeps */)
}

func validateSnapshotSandboxTarget(cb *cubeboxstore.CubeBox, validateHostDeps bool) (string, error) {
	if cb == nil {
		return "", errors.New("sandbox is not found")
	}
	if cb.GetStatus() == nil || cb.GetStatus().Get().State() != cubebox.ContainerState_CONTAINER_RUNNING {
		return "", fmt.Errorf("sandbox %s is not running", cb.ID)
	}
	if validateHostDeps {
		rawHostMounts, err := declaredRawHostMounts(cb.Annotations)
		if err != nil {
			return "", err
		}
		// The main container is created from the sandbox request and must carry
		// every declared host mount. Runtime-created auxiliary containers may
		// omit them, but any host mounts they do carry are still validated below.
		mainContainer := cb.FirstContainer()
		for _, container := range cb.AllContainers() {
			if container == nil {
				continue
			}
			if err := validateRawHostPathVolumes(container.Config, rawHostMounts, container == mainContainer); err != nil {
				return "", err
			}
		}
		if err := validateCommitVolumeSources(cb, rawHostMounts); err != nil {
			return "", err
		}
	}
	rootVolumeName := ""
	for _, container := range cb.AllContainers() {
		if container == nil || container.Config == nil {
			continue
		}
		for _, mount := range container.Config.GetVolumeMounts() {
			if mount == nil || mount.GetContainerPath() != "/" {
				continue
			}
			if rootVolumeName != "" && rootVolumeName != mount.GetName() {
				return "", fmt.Errorf("multiple rootfs volume mounts found: %s and %s", rootVolumeName, mount.GetName())
			}
			rootVolumeName = mount.GetName()
		}
	}
	if rootVolumeName == "" {
		return "", fmt.Errorf("sandbox %s has no writable rootfs volume mount", cb.ID)
	}
	return rootVolumeName, nil
}

func validateCommitVolumeSources(cb *cubeboxstore.CubeBox, rawHostMounts map[string]rawHostMountDeclaration) error {
	if cb == nil {
		return nil
	}
	pluginVolumes, err := declaredPluginVolumes(cb.Annotations)
	if err != nil {
		return err
	}
	if err := validateDeclaredRawHostDirVolumes(cb.Volumes, rawHostMounts); err != nil {
		return err
	}
	if len(cb.Volumes) == 0 {
		for _, container := range cb.AllContainers() {
			if container == nil || container.Config == nil {
				continue
			}
			for _, mount := range container.Config.GetVolumeMounts() {
				if mount != nil && mount.GetContainerPath() != "/" {
					return fmt.Errorf("sandbox %s has volume mounts without persisted volume sources; CommitSandbox cannot verify host dependencies", cb.ID)
				}
			}
		}
		return nil
	}
	usedVolumes := map[string]struct{}{}
	for _, container := range cb.AllContainers() {
		if container == nil || container.Config == nil {
			continue
		}
		for _, mount := range container.Config.GetVolumeMounts() {
			if mount == nil || mount.GetName() == "" {
				continue
			}
			usedVolumes[mount.GetName()] = struct{}{}
		}
	}
	for _, volume := range cb.Volumes {
		if volume == nil || volume.GetName() == "" {
			continue
		}
		if _, ok := usedVolumes[volume.GetName()]; !ok {
			continue
		}
		source := volume.GetVolumeSource()
		if source == nil {
			return fmt.Errorf("volume %s has no persisted source", volume.GetName())
		}
		if plugin := source.GetPluginVolume(); plugin != nil {
			if strings.TrimSpace(plugin.GetDriver()) == "" {
				return fmt.Errorf("plugin_volume %s has an empty driver", volume.GetName())
			}
			if declaredDriver, ok := pluginVolumes[volume.GetName()]; ok && declaredDriver != plugin.GetDriver() {
				return fmt.Errorf("plugin_volume %s driver does not match runtime metadata", volume.GetName())
			}
			continue
		}
		if hostDirs := source.GetHostDirVolumes(); hostDirs != nil {
			if _, ok := rawHostMounts[volume.GetName()]; ok {
				continue
			}
			for _, hostDir := range hostDirs.GetVolumeSources() {
				if hostDir != nil && hostDir.GetHostPath() != "" {
					return fmt.Errorf("host_dir volume %s is not supported by CommitSandbox", volume.GetName())
				}
			}
		}
		if sandboxPath := source.GetSandboxPath(); sandboxPath != nil {
			switch sandboxPath.GetType() {
			case cubebox.SandboxPathType_Directory.String(), cubebox.SandboxPathType_SharedBindMount.String():
				return fmt.Errorf("sandbox_path volume %s with type %s is not supported by CommitSandbox", volume.GetName(), sandboxPath.GetType())
			}
		}
		if emptyVolumeSource(source) {
			if _, ok := pluginVolumes[volume.GetName()]; !ok {
				return fmt.Errorf("volume %s has an unknown empty source", volume.GetName())
			}
		}
	}
	volumeNames := make(map[string]int, len(cb.Volumes))
	for _, volume := range cb.Volumes {
		if volume != nil && volume.GetName() != "" {
			volumeNames[volume.GetName()]++
		}
	}
	for name := range pluginVolumes {
		if _, ok := usedVolumes[name]; !ok {
			return fmt.Errorf("plugin_volume %s is declared but not mounted", name)
		}
		if volumeNames[name] != 1 {
			return fmt.Errorf("plugin_volume %s must have exactly one volume declaration", name)
		}
	}
	return nil
}

func emptyVolumeSource(source *cubebox.VolumeSource) bool {
	return source != nil &&
		source.GetEmptyDir() == nil &&
		source.GetSandboxPath() == nil &&
		source.GetHostDirVolumes() == nil &&
		source.GetImage() == nil &&
		source.GetPluginVolume() == nil
}

func validateDeclaredRawHostDirVolumes(volumes []*cubebox.Volume, declarations map[string]rawHostMountDeclaration) error {
	counts := make(map[string]int, len(declarations))
	for _, volume := range volumes {
		if volume == nil {
			continue
		}
		declaration, ok := declarations[volume.GetName()]
		if !ok {
			continue
		}
		counts[volume.GetName()]++
		if counts[volume.GetName()] > 1 {
			return fmt.Errorf("raw host-mount volume %s is duplicated", volume.GetName())
		}
		hostDirs := volume.GetVolumeSource().GetHostDirVolumes()
		sources := hostDirs.GetVolumeSources()
		if len(sources) != 1 || sources[0] == nil ||
			sources[0].GetName() != volume.GetName() ||
			filepath.Clean(sources[0].GetHostPath()) != declaration.HostPath {
			return fmt.Errorf("host_dir volume %s does not match raw host-mount metadata", volume.GetName())
		}
	}
	for name := range declarations {
		if counts[name] != 1 {
			return fmt.Errorf("raw host-mount volume %s is missing", name)
		}
	}
	return nil
}

func declaredPluginVolumes(annotations map[string]string) (map[string]string, error) {
	result := make(map[string]string)
	if annotations == nil {
		return result, nil
	}
	raw := strings.TrimSpace(annotations[cubebox.AnnotationPluginVolumeSources])
	if raw == "" || raw == "[]" || strings.EqualFold(raw, "null") {
		return result, nil
	}
	var entries []struct {
		Name   string `json:"name"`
		Driver string `json:"driver"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("invalid plugin-volume-sources annotation: %w", err)
	}
	for i, entry := range entries {
		entry.Name = strings.TrimSpace(entry.Name)
		entry.Driver = strings.TrimSpace(entry.Driver)
		if entry.Name == "" || entry.Driver == "" {
			return nil, fmt.Errorf("plugin-volume-sources entry %d requires name and driver", i)
		}
		if _, ok := result[entry.Name]; ok {
			return nil, fmt.Errorf("plugin_volume %s is duplicated in runtime metadata", entry.Name)
		}
		result[entry.Name] = entry.Driver
	}
	return result, nil
}

type rawHostMountDeclaration struct {
	HostPath  string `json:"hostPath"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

func declaredRawHostMounts(annotations map[string]string) (map[string]rawHostMountDeclaration, error) {
	result := make(map[string]rawHostMountDeclaration)
	raw := strings.TrimSpace(annotations["host-mount"])
	if raw == "" || raw == "[]" || strings.EqualFold(raw, "null") {
		return result, nil
	}
	var declarations []rawHostMountDeclaration
	if err := json.Unmarshal([]byte(raw), &declarations); err != nil {
		return nil, fmt.Errorf("invalid host-mount annotation: %w", err)
	}
	for i, declaration := range declarations {
		declaration.HostPath = filepath.Clean(declaration.HostPath)
		declaration.MountPath = filepath.Clean(declaration.MountPath)
		if !filepath.IsAbs(declaration.HostPath) || !filepath.IsAbs(declaration.MountPath) {
			return nil, fmt.Errorf("host-mount entry %d must use absolute hostPath and mountPath", i)
		}
		result[fmt.Sprintf("hostdir-%d", i)] = declaration
	}
	return result, nil
}

func validateRawHostPathVolumes(config *cubebox.ContainerConfig, declarations map[string]rawHostMountDeclaration, requireDeclared bool) error {
	if config == nil {
		if requireDeclared && len(declarations) != 0 {
			return errors.New("container config is missing declared raw host-mount volume mounts")
		}
		return nil
	}
	counts := make(map[string]int, len(declarations))
	for _, mount := range config.GetVolumeMounts() {
		if mount == nil {
			continue
		}
		declaration, ok := declarations[mount.GetName()]
		if !ok {
			if mount.GetHostPath() != "" {
				return fmt.Errorf("hostPath volume mount %s is not declared by raw host-mount metadata", mount.GetName())
			}
			continue
		}
		counts[mount.GetName()]++
		if counts[mount.GetName()] > 1 {
			return fmt.Errorf("raw host-mount volume mount %s is duplicated", mount.GetName())
		}
		if mount.GetHostPath() == "" {
			return fmt.Errorf("raw host-mount volume mount %s has no hostPath", mount.GetName())
		}
		if filepath.Clean(mount.GetHostPath()) != declaration.HostPath ||
			filepath.Clean(mount.GetContainerPath()) != declaration.MountPath ||
			mount.GetReadonly() != declaration.ReadOnly {
			return fmt.Errorf("hostPath volume mount %s does not match raw host-mount metadata", mount.GetName())
		}
	}
	// Only the main container must contain every declaration. Auxiliary
	// containers are allowed to use none or a subset of the sandbox mounts.
	if requireDeclared {
		for name := range declarations {
			if counts[name] != 1 {
				return fmt.Errorf("raw host-mount volume mount %s is missing", name)
			}
		}
	}
	return nil
}

func (s *service) CleanupTemplate(ctx context.Context, req *cubebox.CleanupTemplateRequest) (*cubebox.CleanupTemplateResponse, error) {
	return s.cleanupTemplate(ctx, req, true)
}

// Test hooks so cleanupTemplate keep vs delete can run without cubecow.
var (
	getLocalSnapshotForFn      = storage.GetLocalSnapshotFor
	cleanupIsCowBackend        = storage.IsCowBackend
	cleanupReleaseS3Metadata   = storage.ReleaseS3MetadataVolume
	cleanupObjectsFor          = storage.CleanupObjectsFor
	cleanupTemplateLocalDataFn = storage.CleanupTemplateLocalData
	cleanupJFSConfigured       = storage.JFSConfigured
	cleanupCubestorConfigured  = storage.CubestorConfigured
)

// cleanupTemplate removes a catalog package. honorLivePauseKeep is true for
// the Master RPC: Resume still needs the pause catalog (XFS mmap, S3
// Snapshot last-restore), so a Cleanup of that snap while a live sandbox
// holds cube.master.pause.snapshot.id is a successful no-op. Cubelet's own
// next-Pause / Destroy GC passes false.
func (s *service) cleanupTemplate(ctx context.Context, req *cubebox.CleanupTemplateRequest, honorLivePauseKeep bool) (*cubebox.CleanupTemplateResponse, error) {
	rsp := &cubebox.CleanupTemplateResponse{
		RequestID:  req.GetRequestID(),
		TemplateID: strings.TrimSpace(req.GetTemplateID()),
		Ret:        &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}
	if rsp.TemplateID == "" {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "templateID is required"
		return rsp, nil
	}
	if err := pathutil.ValidateSafeID(rsp.TemplateID); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid templateID: %v", err)
		return rsp, nil
	}
	// snapshot_path is deprecated as of v4: cubelet resolves it from local
	// catalog. We still validate it for backward compatibility so old masters
	// can keep talking to new cubelets during a coordinated upgrade.
	if sp := req.GetSnapshotPath(); sp != "" {
		if err := pathutil.ValidateNoTraversal(sp); err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
			rsp.Ret.RetMsg = fmt.Sprintf("invalid snapshotPath: %v", err)
			return rsp, nil
		}
	}
	backend, err := resolveRequestStorageBackend(req.GetBackend())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	entry, catErr := getLocalSnapshotForFn(ctx, backend, rsp.TemplateID)
	if errors.Is(catErr, storage.ErrSnapshotCatalogNotFound) {
		if other := otherCowBackend(backend); other != backend {
			if alt, altErr := getLocalSnapshotForFn(ctx, other, rsp.TemplateID); altErr == nil {
				backend = other
				entry = alt
			}
		}
	}
	releaseCleanup, err := storage.BeginS3PackageCleanup(ctx, backend, rsp.TemplateID)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	defer releaseCleanup()
	// Master asks every node to drop a shared jfs/cubestor package, and a node
	// without that backend enabled never held one.
	if entry == nil && backend == cow.BackendJFS && !cleanupJFSConfigured() {
		return rsp, nil
	}
	if entry == nil && backend == cow.BackendCubestor && !cleanupCubestorConfigured() {
		return rsp, nil
	}
	if shouldKeepLivePausePackage(honorLivePauseKeep, s.listCubeboxes(), rsp.TemplateID, catalogKindForKeep(entry)) {
		log.G(ctx).Infof("CleanupTemplate %s: keeping pause package; a live sandbox still restores from it",
			rsp.TemplateID)
		return rsp, nil
	}
	if backend == cow.BackendCubestor {
		if err := storage.WaitCubestorSnapshotPublish(ctx, rsp.TemplateID); err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = err.Error()
			return rsp, nil
		}
	}
	refs, snapshotPath, err := resolveCleanupRefs(ctx, backend, rsp.TemplateID, req.GetObjects(), req.GetSnapshotPath())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	// The on-disk package (S3 pause-snapshots/snapshots home) and its catalog
	// are the only record of which cubecow objects are still out there, so
	// they outlive a failed object sweep and a retry can pick up where this
	// one stopped. Objects already gone count as cleaned, so a Resume that
	// consumed the pause package still drops the dir here.
	if cleanupIsCowBackend() {
		if err := cleanupReleaseS3Metadata(ctx, backend, rsp.TemplateID); err != nil {
			log.G(ctx).Warnf("CleanupTemplate %s: s3 metadata umount: %v", rsp.TemplateID, err)
		}
		if err := cleanupObjectsFor(ctx, backend, refs); err != nil {
			log.G(ctx).Warnf("CleanupTemplate %s: cubecow object cleanup, keeping package for retry: %v",
				rsp.TemplateID, err)
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = fmt.Sprintf("failed to cleanup cubecow objects: %v", err)
			return rsp, nil
		}
	}
	if err := cleanupTemplateLocalDataFn(ctx, rsp.TemplateID, snapshotPath); err != nil {
		rerr, _ := ret.FromError(err)
		if rerr == nil || rerr.Code() == 0 {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = err.Error()
			return rsp, nil
		}
		rsp.Ret.RetCode = rerr.Code()
		rsp.Ret.RetMsg = rerr.Message()
	}
	if backend == cow.BackendCubestor {
		if err := storage.RemoveCubestorSnapshotMetadata(rsp.TemplateID); err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = err.Error()
			return rsp, nil
		}
	}
	storage.DeleteSnapshotCatalogFor(backend, rsp.TemplateID)
	return rsp, nil
}

// resolveCleanupRefs is the v4 catalog-first resolution for CleanupTemplate.
// Priority:
//  1. caller-supplied Objects (legacy master compatibility) -> parse as-is
//  2. local snapshot catalog hit -> derive rootfs/memory/build_rootfs from
//     entry; prefer entry.SnapshotPath over caller-supplied
//  3. deterministic fallback (DefaultTemplateObjectRefs) with caller-supplied
//     snapshot path; logs catalog miss for operability
//
// snapshotPath returned is what CleanupTemplateLocalData should remove on disk;
// catalog entry SnapshotPath wins over caller-supplied path when both exist.
func resolveCleanupRefs(ctx context.Context, backend, templateID string, objects []*cubebox.CowObjectRef, callerSnapshotPath string) ([]storage.CowObjectRef, string, error) {
	if len(objects) > 0 {
		refs, err := parseCowObjectRefs(objects)
		if err != nil {
			return nil, "", err
		}
		return finalizeCleanupRefs(backend, templateID, refs), ensureSnapshotCleanupPath(ctx, backend, templateID, callerSnapshotPath), nil
	}
	entry, err := storage.GetLocalSnapshotFor(ctx, backend, templateID)
	if err != nil || entry == nil {
		if other := otherCowBackend(backend); other != backend {
			if alt, altErr := storage.GetLocalSnapshotFor(ctx, other, templateID); altErr == nil && alt != nil {
				entry, err, backend = alt, nil, other
			}
		}
	}
	if err == nil && entry != nil {
		refs := cubecowRefsFromCatalogEntry(templateID, entry)
		snapshotPath := strings.TrimSpace(entry.SnapshotPath)
		if snapshotPath == "" {
			snapshotPath = callerSnapshotPath
		}
		return finalizeCleanupRefs(backend, templateID, refs), ensureSnapshotCleanupPath(ctx, backend, templateID, snapshotPath), nil
	}
	if err != nil && !errors.Is(err, storage.ErrSnapshotCatalogNotFound) {
		log.G(ctx).Warnf("CleanupTemplate %s: catalog lookup failed (%v); falling back to deterministic refs", templateID, err)
	} else {
		log.G(ctx).Warnf("CleanupTemplate %s: catalog miss; falling back to deterministic refs", templateID)
	}
	return finalizeCleanupRefs(backend, templateID, storage.DefaultTemplateObjectRefs(templateID)), ensureSnapshotCleanupPath(ctx, backend, templateID, callerSnapshotPath), nil
}

func finalizeCleanupRefs(backend, templateID string, refs []storage.CowObjectRef) []storage.CowObjectRef {
	normalized, err := cow.NormalizeBackend(backend)
	if err != nil || normalized != cow.BackendS3 {
		return refs
	}
	return storage.AppendS3SealedPackageCleanupRefs(templateID, refs)
}

func otherCowBackend(backend string) string {
	normalized, err := resolveRequestStorageBackend(backend)
	if err == nil && normalized == cow.BackendCubestor {
		return cow.BackendCubestor
	}
	if err == nil && normalized == cow.BackendS3 {
		return cow.BackendXFS
	}
	return cow.BackendS3
}

func ensureSnapshotCleanupPath(ctx context.Context, backend, templateID, snapshotPath string) string {
	if strings.TrimSpace(snapshotPath) != "" {
		return snapshotPath
	}
	if err := pathutil.ValidateSafeID(templateID); err != nil {
		log.G(ctx).Warnf("CleanupTemplate %s: cannot derive snapshot dir, unsafe templateID: %v", templateID, err)
		return snapshotPath
	}
	for _, kind := range []string{storage.SnapshotKindPause, storage.SnapshotKindNormal} {
		home := storage.SnapshotHome(backend, kind, templateID)
		if home == "" {
			continue
		}
		if _, err := os.Stat(home); err == nil {
			log.G(ctx).Infof("CleanupTemplate %s: using existing snapshot dir %q", templateID, home)
			return home
		}
	}
	root := snapshotRootForBackend(backend)
	guessed := filepath.Join(root, "cubebox", templateID)
	if b, berr := resolveRequestStorageBackend(backend); berr == nil && b == cow.BackendS3 {
		guessed = storage.SnapshotHome(backend, storage.SnapshotKindNormal, templateID)
	}
	if _, err := pathutil.ValidatePathUnderBase(root, guessed); err != nil {
		log.G(ctx).Warnf("CleanupTemplate %s: derived snapshot dir %q rejected: %v", templateID, guessed, err)
		return snapshotPath
	}
	log.G(ctx).Infof("CleanupTemplate %s: derived deterministic snapshot dir %q for cleanup", templateID, guessed)
	return guessed
}

func cubecowRefsFromCatalogEntry(templateID string, entry *storage.SnapshotCatalogEntry) []storage.CowObjectRef {
	if entry == nil {
		return storage.DefaultTemplateObjectRefs(templateID)
	}
	refs := make([]storage.CowObjectRef, 0, 3)
	if name := strings.TrimSpace(entry.RootfsVol); name != "" {
		refs = append(refs, storage.CowObjectRef{Name: name, Kind: entry.RootfsKind, Role: "rootfs"})
	}
	if name := strings.TrimSpace(entry.MemoryVol); name != "" {
		refs = append(refs, storage.CowObjectRef{Name: name, Kind: entry.MemoryKind, Role: "memory"})
	}
	if name := strings.TrimSpace(entry.BuildRootfsVol); name != "" {
		refs = append(refs, storage.CowObjectRef{Name: name, Kind: entry.BuildRootfsKind, Role: "build_rootfs"})
	}
	if name := strings.TrimSpace(entry.MetadataVol); name != "" && !storage.IsS3MetadataBaseName(name) {
		kind := strings.TrimSpace(entry.MetadataKind)
		if kind == "" {
			kind = storage.CowKindSnapshot
		}
		refs = append(refs, storage.CowObjectRef{Name: name, Kind: kind, Role: "metadata"})
	}
	if len(refs) == 0 {
		return storage.DefaultTemplateObjectRefs(templateID)
	}
	return refs
}

func parseCowObjectRefs(objects []*cubebox.CowObjectRef) ([]storage.CowObjectRef, error) {
	refs := make([]storage.CowObjectRef, 0, len(objects))
	for _, object := range objects {
		if object == nil {
			continue
		}
		name := strings.TrimSpace(object.GetName())
		role := strings.TrimSpace(object.GetRole())
		kind := strings.TrimSpace(object.GetKind())
		if name == "" {
			continue
		}
		if err := pathutil.ValidateSafeID(name); err != nil {
			return nil, fmt.Errorf("invalid object name %q: %v", name, err)
		}
		if role == "" {
			return nil, fmt.Errorf("object role is required for %q", name)
		}
		refs = append(refs, storage.CowObjectRef{
			Name: name,
			Kind: kind,
			Role: role,
		})
	}
	return refs, nil
}
