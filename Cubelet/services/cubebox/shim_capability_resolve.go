// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker/go-metrics"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

var (
	// A resolution is counted every time Cubelet works out what a sandbox's shim
	// or guest agent can do. The source label is the useful part: a cluster still
	// reporting `legacy-table` for live sandboxes has not finished rolling the
	// artifact out, and `none` means those sandboxes keep the pre-mechanism
	// behaviour.
	shimCapabilityResolutions metrics.LabeledCounter
	// Decision counts, by path and by the source that chose it. Only decisions
	// the capability mechanism actually makes are counted, so the sum is a direct
	// answer to "how many captures took each path".
	shimCapabilityDecisions metrics.LabeledCounter
)

func init() {
	ns := metrics.NewNamespace("cubebox", "shim", nil)
	shimCapabilityResolutions = ns.NewLabeledCounter(
		"capability_resolutions",
		"Resolutions of a sandbox component's capabilities, by the source that answered.",
		"component", "source",
	)
	shimCapabilityDecisions = ns.NewLabeledCounter(
		"capability_decisions",
		"Snapshot and pause path selections, by decision and the capability source that made it.",
		"decision", "source",
	)
	metrics.Register(ns)
}

// Decision labels. Kept as constants so the metric vocabulary is reviewable in
// one place instead of being scattered as string literals at the call sites.
const (
	decisionCoordinatedCapture  = "coordinated_capture"
	decisionLegacyCapture       = "legacy_capture"
	decisionFsOnlyRefused       = "fs_only_refused"
	decisionRootfsResizeRefused = "rootfs_resize_refused"
)

// Component labels for the resolution counter.
const (
	componentShim  = "cube-shim"
	componentAgent = "cube-agent"
)

func recordCapabilityResolution(component string, resolved capability.Resolved) {
	source := resolved.Source
	if source == "" {
		source = capability.SourceNone
	}
	shimCapabilityResolutions.WithValues(component, string(source)).Inc()
}

func recordShimCapabilityDecision(decision string, resolved capability.Resolved) {
	source := resolved.Source
	if source == "" {
		source = capability.SourceNone
	}
	shimCapabilityDecisions.WithValues(decision, string(source)).Inc()
}

// componentCapabilityCache is the node-wide answer table. Capabilities are a pure
// function of the artifact tree and the pinned version, both fixed when a sandbox
// is created, so one entry serves every sandbox started from that build.
var componentCapabilityCache = capability.NewCache()

// sandboxShimSelectedPath returns the absolute path the sandbox's shim was started
// from, or "" when the sandbox carries none.
//
// The precedence must mirror withRuntimePathOpt in cube_container_create.go, which
// is what selects the shim binary. A mismatch would read another build's
// declaration. The live toolbox path is not a source: an upgraded node points it
// at a newer shim.
//
// This is the cache key's path component, so it stays the recorded string and is
// never canonicalised against the filesystem.
func sandboxShimSelectedPath(cb *cubeboxstore.CubeBox) string {
	if cb == nil {
		return ""
	}
	// Same order, last writer wins, as withRuntimePathOpt.
	var selected string
	if cb.OciRuntime != nil && cb.OciRuntime.Path != "" {
		selected = cb.OciRuntime.Path
	}
	if cb.LocalRunTemplate != nil {
		if shim, ok := cb.LocalRunTemplate.Componts[templatetypes.CubeComponentCubeShim]; ok {
			if path := strings.TrimSpace(shim.Component.Path); path != "" {
				selected = path
			}
		}
	}
	if path := strings.TrimSpace(cb.Annotations[constants.AnnotationCubeletInternalRuntimePath]); path != "" {
		selected = path
	}
	if !strings.HasPrefix(selected, "/") {
		return ""
	}
	return selected
}

// sandboxAgentSelectedPath returns the absolute path to the cube-agent payload the
// sandbox boots with. The agent path is fixed at create time and only recorded in
// the run template; the live toolbox would describe whatever is installed now.
func sandboxAgentSelectedPath(cb *cubeboxstore.CubeBox) string {
	if cb == nil || cb.LocalRunTemplate == nil {
		return ""
	}
	agent, ok := cb.LocalRunTemplate.Componts[templatetypes.CubeComponentCubeAgent]
	if !ok {
		return ""
	}
	path := strings.TrimSpace(agent.Component.Path)
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	return path
}

// resolveSandboxShimCapabilities resolves a sandbox's shim capabilities from the
// most trustworthy source available.
func (l *local) resolveSandboxShimCapabilities(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	return resolveShimCapabilitiesFor(ctx, cb)
}

// Snapshot and pause use the same resolution as the create path, so the path a
// capture takes and the path a pause takes can never be chosen from two different
// answers.
func (s *service) resolveSandboxShimCapabilities(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	return resolveShimCapabilitiesFor(ctx, cb)
}

// resolveShimCapabilitiesFor is the single implementation behind both wrappers.
// Only the artifact and the frozen table are consulted: nothing is published by a
// running shim.
func resolveShimCapabilitiesFor(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	if cb == nil {
		return capability.Resolved{Source: capability.SourceNone}
	}
	selected := sandboxShimSelectedPath(cb)
	version, versionSource := pinnedShimVersion(cb)

	resolved := componentCapabilityCache.Get(componentShim, selected, version,
		func() capability.Resolved {
			return capability.Resolve(capability.ArtifactDirFor(selected), version,
				func(source capability.Source, err error) {
					log.G(ctx).Warnf("sandbox %s: shim capability source %s is unusable, falling through: %v",
						sandboxIdentity(cb), source, err)
				})
		})

	if resolved.Version == "" {
		resolved.Version = version
	}
	recordCapabilityResolution(componentShim, resolved)
	log.G(ctx).Debugf("sandbox %s: shim capabilities source=%s version=%q pin_source=%s declared=%v",
		sandboxIdentity(cb), resolved.Source, resolved.Version, versionSource,
		resolved.Capabilities.Names())

	return resolved
}

// resolveSandboxGuestCapabilities resolves what the guest agent behind one sandbox
// can do, using the agent artifact of the version the sandbox was created with.
func (s *service) resolveSandboxGuestCapabilities(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	return resolveGuestCapabilitiesFor(ctx, cb)
}

// resolveSandboxGuestCapabilities is the create path's entry point for the same
// resolution, so a capture decision and a create-time record cannot disagree.
func (l *local) resolveSandboxGuestCapabilities(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	return resolveGuestCapabilitiesFor(ctx, cb)
}

func resolveGuestCapabilitiesFor(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	if cb == nil {
		return capability.Resolved{Source: capability.SourceNone}
	}
	selected := sandboxAgentSelectedPath(cb)
	version, versionSource := pinnedComponentVersion(cb, templatetypes.CubeComponentCubeAgent)

	resolved := componentCapabilityCache.Get(componentAgent, selected, version,
		func() capability.Resolved {
			return capability.ResolveGuest(capability.ArtifactDirFor(selected), version,
				func(source capability.Source, err error) {
					log.G(ctx).Warnf("sandbox %s: agent capability source %s is unusable, falling through: %v",
						sandboxIdentity(cb), source, err)
				})
		})
	if resolved.Version == "" {
		resolved.Version = version
	}
	recordCapabilityResolution(componentAgent, resolved)
	log.G(ctx).Debugf("sandbox %s: agent capabilities source=%s version=%q pin_source=%s declared=%v",
		sandboxIdentity(cb), resolved.Source, resolved.Version, versionSource,
		resolved.Capabilities.Names())
	return resolved
}

// shimCapabilitiesForPause uses the same resolution as the snapshot paths: the
// node-wide cache answers, so no per-sandbox record is read or written.
func (s *service) shimCapabilitiesForPause(ctx context.Context, cb *cubeboxstore.CubeBox) capability.Resolved {
	return s.resolveSandboxShimCapabilities(ctx, cb)
}

// pauseContentRebaseEnabled requires a positive declaration for the actual
// versioned shim path. A default toolbox path (even with a recorded version),
// a runtime override pointing elsewhere, and the frozen table cannot opt in.
func pauseContentRebaseEnabled(cb *cubeboxstore.CubeBox, backend string, resolved capability.Resolved) bool {
	if os.Getenv(pauseContentRebaseEnv) != "1" || backend != cow.BackendXFS ||
		resolved.Source != capability.SourceArtifact ||
		!resolved.Capabilities.Has(capability.CapUpdatePauseToSnapshotContentRebase, capability.LevelInitial) {
		return false
	}
	version, _ := pinnedShimVersion(cb)
	if version == "" || cb.LocalRunTemplate == nil {
		return false
	}
	name := templatetypes.CubeComponentCubeShim
	shim := cb.LocalRunTemplate.Componts[name].Component
	selected := sandboxShimSelectedPath(cb)
	if selected == "" || selected != shim.Path || templatetypes.InventoryVersionKey(shim.Version) != version {
		return false
	}
	// Unlike the capability resolver, task creation honors even an empty
	// runtime override. In that case the artifact above is not the live shim.
	if override, ok := cb.Annotations[constants.AnnotationCubeletInternalRuntimePath]; ok && override != selected {
		return false
	}
	root := templatetypes.VersionedComponentDir(getComponentManager().Config().VersionedBaseDir, name, version)
	return filepath.Clean(root) == capability.ArtifactDirFor(selected)
}

// capturePathDecision reports which capture path a full snapshot will take, and
// records it. Keeping the decision and the log line in one function means the
// metric cannot describe a path other than the one the caller then takes.
func capturePathDecision(logger snapshotPathLogger, resolved capability.Resolved) bool {
	coordinated := resolved.Capabilities.Has(capability.CapUpdateSnapshotCapture, 1)
	decision := decisionLegacyCapture
	if coordinated {
		decision = decisionCoordinatedCapture
	}
	recordShimCapabilityDecision(decision, resolved)
	if !coordinated {
		logSnapshotPathSelection(logger, resolved)
	}
	return coordinated
}

// fsOnlyRefusal reports why a filesystem-only capture cannot be attempted, or ""
// when it may proceed. Two independent questions: does the shim implement the mode,
// and can the guest agent freeze a filesystem.
//
// Only a positive answer refuses up front. SourceNone (a component that predates
// the mechanism, or an unordered version) proceeds: the capture is attempted and
// the artifact inspected afterwards, which is the pre-mechanism behaviour.
func fsOnlyRefusal(shim capability.Resolved, guest capability.Resolved, mode snapshotmode.Mode) string {
	if !mode.IsFsOnly() {
		return ""
	}
	if shim.Source != capability.SourceNone &&
		!shim.Capabilities.Has(capability.CapUpdateSnapshotCaptureFSOnly, 1) {
		recordShimCapabilityDecision(decisionFsOnlyRefused, shim)
		return snapshotmode.ErrFilesystemOnlyUnsupported
	}
	if guest.Source != capability.SourceNone &&
		!guest.Capabilities.Has(capability.CapGuestFSFreeze, 1) {
		recordShimCapabilityDecision(decisionFsOnlyRefused, guest)
		return snapshotmode.ErrFilesystemOnlyFreezeUnsupported
	}
	return ""
}

// fsOnlyRefusalMessage renders the refusal from fsOnlyRefusal, naming the
// component that actually refused.
func fsOnlyRefusalMessage(refusal string, shim, guest capability.Resolved) string {
	if refusal == snapshotmode.ErrFilesystemOnlyFreezeUnsupported {
		return fmt.Sprintf("%s: guest agent %q cannot freeze a filesystem", refusal, guest.Version)
	}
	return fmt.Sprintf("%s: shim %q does not support filesystem-only snapshots", refusal, shim.Version)
}

func storageInfoNeedsRootfsResize(storageInfo interface{}) bool {
	info, ok := storageInfo.(*storage.StorageInfo)
	if !ok || info == nil {
		return false
	}
	for _, vol := range info.Volumes {
		if vol != nil && vol.NeedResize {
			return true
		}
	}
	return false
}

func rootfsResizeCapabilitiesLacking(shim, guest capability.Resolved) bool {
	return !shim.Capabilities.Has(capability.CapRootfsResize, capability.LevelInitial) ||
		!guest.Capabilities.Has(capability.CapGuestFSResize, capability.LevelInitial)
}

// rootfsResizeRefusal gates create-time online rootfs expansion fail-closed on
// both the pinned cube-shim and cube-agent declarations. Templates/snapshots
// built before rootfs resize support pin older components whose capabilities
// omit `rootfs.resize` / `guest.fs_resize`; refusing up front avoids opaque
// snapshot-metadata failures on restore and silent unresized ext4 on cold boot.
func rootfsResizeRefusal(shim, guest capability.Resolved) string {
	if !shim.Capabilities.Has(capability.CapRootfsResize, capability.LevelInitial) {
		recordShimCapabilityDecision(decisionRootfsResizeRefused, shim)
		return fmt.Sprintf(
			"rootfs resize requires a resize-capable cube-shim (pinned version %q lacks capability %s); upgrade node components and rebuild the template or snapshot",
			shim.Version, capability.CapRootfsResize,
		)
	}
	if !guest.Capabilities.Has(capability.CapGuestFSResize, capability.LevelInitial) {
		recordShimCapabilityDecision(decisionRootfsResizeRefused, guest)
		return fmt.Sprintf(
			"rootfs resize requires a resize-capable cube-agent (pinned version %q lacks capability %s); upgrade node components and rebuild the template or snapshot",
			guest.Version, capability.CapGuestFSResize,
		)
	}
	return ""
}

// preflightRootfsResizeCapabilities runs before storage allocates or resizes
// the rootfs volume so unsupported templates/snapshots fail fast without
// cloning and rolling back a CoW volume.
func (l *local) preflightRootfsResizeCapabilities(
	ctx context.Context,
	flowOpts *workflow.CreateContext,
	needsResize func() bool,
) error {
	if flowOpts == nil || flowOpts.ReqInfo == nil || needsResize == nil {
		return nil
	}
	ociRuntime, err := l.getSandboxRuntime(flowOpts.ReqInfo)
	if err != nil {
		return nil
	}
	probe := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID:          flowOpts.SandboxID,
			SandboxID:   flowOpts.SandboxID,
			Annotations: flowOpts.ReqInfo.GetAnnotations(),
		},
		OciRuntime:       &ociRuntime,
		LocalRunTemplate: flowOpts.LocalRunTemplate.Clone(),
	}
	if err := seedCubeBoxComponentVersionsFromRequest(probe, flowOpts); err != nil {
		return nil
	}
	if needsComponentEnsureForRootfsPreflight(probe) {
		if err := EnsureCubeBoxComponents(ctx, probe); err != nil {
			return nil
		}
	}
	shimCap := l.resolveSandboxShimCapabilities(ctx, probe)
	guestCap := l.resolveSandboxGuestCapabilities(ctx, probe)
	if !rootfsResizeCapabilitiesLacking(shimCap, guestCap) {
		return nil
	}
	if !needsResize() {
		return nil
	}
	if refusal := rootfsResizeRefusal(shimCap, guestCap); refusal != "" {
		return ret.Err(errorcode.ErrorCode_PreConditionFailed, refusal)
	}
	return nil
}

// needsComponentEnsureForRootfsPreflight reports whether cube-shim or
// cube-agent still needs ComponentManager.Ensure to materialize its inventory
// path (e.g. an explicit shim migration override). On the common create path,
// appsnapshot already populated absolute paths for the pinned versions, so
// skipping Ensure avoids redundant stat syscalls on every sandbox create.
func needsComponentEnsureForRootfsPreflight(cb *cubeboxstore.CubeBox) bool {
	if cb == nil || len(cb.ComponentVersions) == 0 {
		return false
	}
	for _, name := range []string{
		templatetypes.CubeComponentCubeShim,
		templatetypes.CubeComponentCubeAgent,
	} {
		wantVer := templatetypes.InventoryVersionKey(cb.ComponentVersions[name])
		if wantVer == "" {
			continue
		}
		if cb.LocalRunTemplate == nil {
			return true
		}
		comp, ok := cb.LocalRunTemplate.Componts[name]
		if !ok {
			return true
		}
		if !strings.HasPrefix(strings.TrimSpace(comp.Component.Path), "/") {
			return true
		}
		if templatetypes.InventoryVersionKey(comp.Component.Version) != wantVer {
			return true
		}
	}
	return false
}

// shimSupportsCheckPauseAllowed reports whether the pause preflight may be called.
// Nothing known means attempt it: an older shim rejects the action and falls through
// to PauseToSnapshot at the cost of one round trip.
func shimSupportsCheckPauseAllowed(resolved capability.Resolved) bool {
	if resolved.Source == capability.SourceNone {
		return true
	}
	return resolved.Capabilities.Has(capability.CapUpdateCheckPauseAllowed, 1)
}

// classifyShimError reports how err should be classified. With `errors.coded` the
// code decides; an unrecognised code falls through to the prose match, so a build
// that misses a code on one path still gets the retry it triggers.
func classifyShimError(err error, resolved capability.Resolved) shimErrorKind {
	if err == nil {
		return shimErrorNone
	}
	message := err.Error()
	if resolved.Capabilities.Has(capability.CapErrorsCoded, 1) {
		switch {
		case strings.Contains(message, capability.ErrCodePauseBusy):
			return shimErrorPauseBusy
		case strings.Contains(message, capability.ErrCodeUnknownAction):
			return shimErrorUnknownAction
		}
	}
	// Prose fallback: the only wording match in Cubelet.
	if strings.Contains(message, capability.LegacyUnknownActionFragment+shimSnapshotCaptureAction) {
		return shimErrorUnknownAction
	}
	if isPauseBusyReject(message) {
		return shimErrorPauseBusy
	}
	return shimErrorOther
}

type shimErrorKind int

const (
	shimErrorNone shimErrorKind = iota
	// shimErrorUnknownAction is the shim refusing the capture action itself.
	shimErrorUnknownAction
	// shimErrorPauseBusy is open exec sessions blocking a pause.
	shimErrorPauseBusy
	shimErrorOther
)

// shimRejectsCapture reports whether err is the shim refusing the coordinated
// capture action because it does not implement it.
func shimRejectsCapture(err error, resolved capability.Resolved) bool {
	return classifyShimError(err, resolved) == shimErrorUnknownAction
}

// isPauseBusyReject reports a shim pause refusal. It understands both the coded
// form and the pre-capability wording, so it works across a rolling upgrade in
// either direction.
func isPauseBusyReject(message string) bool {
	if capability.CodedErrorCode(message) == capability.ErrCodePauseBusy {
		return true
	}
	lower := strings.ToLower(message)
	for _, fragment := range capability.LegacyPauseBusyFragments {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}
