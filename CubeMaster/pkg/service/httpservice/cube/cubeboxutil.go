// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

var (
	resolveSnapshotReadyNodeScopeFn       = templatecenter.ResolveSnapshotReadyNodeScope
	resolveSnapshotReadyReplicaFn         = templatecenter.ResolveSnapshotReadyReplica
	resolveTemplateReadyReplicaFn         = templatecenter.ResolveTemplateReadyReplica
	resolveSharedCommittedTemplateScopeFn = templatecenter.ResolveSharedCommittedTemplateScope
	getSnapshotRestoreSourceFn            = templatecenter.GetSnapshotRestoreSource
	decideRestorePlacementFn              = restoreplace.Decide
	ensureSnapshotReadyForNewUseFn        = templatecenter.EnsureSnapshotReadyForNewUse
)

func getCubeboxReqTemplate() (*types.CreateCubeSandboxReq, error) {
	if config.GetConfig().ReqTemplateConf == nil || config.GetConfig().ReqTemplateConf.CubeBoxReqTemplate == "" {
		return nil, errors.New("cubebox instance type requires CubeBoxReqTemplate configuration")
	}

	templateReq := &types.CreateCubeSandboxReq{}
	err := utils.JSONTool.UnmarshalFromString(config.GetConfig().ReqTemplateConf.CubeBoxReqTemplate, templateReq)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal CubeBoxReqTemplate: %w", err)
	}

	return templateReq, nil
}

//go:noinline
func dealCubeboxReqTemplateByLocalConfig(ctx context.Context, reqInOut *types.CreateCubeSandboxReq) error {
	if reqInOut.InstanceType != cubebox.InstanceType_cubebox.String() {
		return nil
	}

	if config.GetConfig().ReqTemplateConf == nil || config.GetConfig().ReqTemplateConf.CubeBoxReqTemplate == "" {
		return errors.New("cubebox instance type requires CubeBoxReqTemplate configuration")
	}

	templateReq, err := getCubeboxReqTemplate()
	if err != nil {
		return fmt.Errorf("failed to unmarshal CubeBoxReqTemplate: %w", err)
	}

	if err := validateContainerRequirements(reqInOut); err != nil {
		return err
	}
	if err := validateTemplateRequirements(templateReq, reqInOut); err != nil {
		return err
	}

	dealVolumeTemplate(reqInOut.Volumes, templateReq.Volumes)

	for i, ctr := range reqInOut.Containers {
		if err := applyTemplateToContainer(ctr, templateReq.Containers[i], i); err != nil {
			return err
		}
	}

	applyTemplateAnnotationsAndLabels(templateReq, reqInOut)
	if err := mergeTemplateNetwork(templateReq, reqInOut); err != nil {
		return err
	}

	if templateReq.NetworkType != "" {
		reqInOut.NetworkType = templateReq.NetworkType
	}

	sandbox.CopyTemplateRestartFields(templateReq, reqInOut)
	log.G(ctx).Infof("Successfully dealCubeboxReqTemplateByLocalConfig: %s", sandbox.SafePrintCreateCubeSandboxReq(reqInOut))
	return nil
}

func validateContainerRequirements(req *types.CreateCubeSandboxReq) error {
	if len(req.Volumes) <= 0 {
		return errors.New("volume configuration is required")
	}
	if len(req.Containers) <= 0 {
		return errors.New("at least one container is required")
	}
	return nil
}

func validateTemplateRequirements(templateReq *types.CreateCubeSandboxReq, req *types.CreateCubeSandboxReq) error {
	if len(templateReq.Containers) < len(req.Containers) {
		return fmt.Errorf("template containers count (%d) is less than request containers count (%d)",
			len(templateReq.Containers), len(req.Containers))
	}
	return nil
}

func applyTemplateToContainer(ctr *types.Container, templateCtr *types.Container, index int) error {
	if ctr.Name == "" {
		ctr.Name = templateCtr.Name
		if ctr.Name == "" {
			ctr.Name = "cubebox_" + strconv.Itoa(index)
		}
	}

	if ctr.Image == nil {
		ctr.Image = &types.ImageSpec{}
	}
	applyTemplateImageSpec(templateCtr.Image, ctr.Image)

	if ctr.Resources == nil {
		ctr.Resources = &types.Resource{}
	}
	applyTemplateResources(templateCtr.Resources, ctr.Resources)

	ctr.Syscalls = templateCtr.Syscalls
	ctr.Sysctls = templateCtr.Sysctls
	// A request's security context replaces the template's as a whole: its bool
	// fields cannot tell "unset" from false, so a field-level merge is unsound.
	if ctr.SecurityContext == nil {
		ctr.SecurityContext = templateCtr.SecurityContext
	}

	ctr.Envs = append(ctr.Envs, templateCtr.Envs...)
	applyTemplateVolumeMounts(templateCtr, ctr)

	if !isContainerReqWhiteTag("WorkingDir") {
		ctr.WorkingDir = templateCtr.WorkingDir
	}

	if !isContainerReqWhiteTag("RLimit") {
		ctr.RLimit = templateCtr.RLimit
	}
	if !isContainerReqWhiteTag("DnsConfig") {
		ctr.DnsConfig = templateCtr.DnsConfig
	}
	if !isContainerReqWhiteTag("HostAliases") {
		ctr.HostAliases = templateCtr.HostAliases
	}
	if !isContainerReqWhiteTag("Poststop") {
		ctr.Poststop = templateCtr.Poststop
	}
	if !isContainerReqWhiteTag("Prestop") {
		ctr.Prestop = templateCtr.Prestop
	}
	if ctr.LivenessProbe == nil {
		ctr.LivenessProbe = templateCtr.LivenessProbe
	}
	if ctr.Lifecycle == nil {
		ctr.Lifecycle = templateCtr.Lifecycle
	}

	return nil
}

func applyTemplateVolumeMounts(templateCtr *types.Container, ctr *types.Container) {

	existNames := make(map[string]struct{})
	existPaths := make(map[string]struct{})
	for _, vm := range ctr.VolumeMounts {
		if vm == nil {
			continue
		}
		if vm.Name != "" {
			existNames[vm.Name] = struct{}{}
		}
		if vm.ContainerPath != "" {
			existPaths[vm.ContainerPath] = struct{}{}
		}
	}

	for _, vm := range templateCtr.VolumeMounts {
		if vm == nil {
			continue
		}
		_, nameExist := existNames[vm.Name]
		_, pathExist := existPaths[vm.ContainerPath]
		if !nameExist && !pathExist {
			ctr.VolumeMounts = append(ctr.VolumeMounts, vm)
			if vm.Name != "" {
				existNames[vm.Name] = struct{}{}
			}
			if vm.ContainerPath != "" {
				existPaths[vm.ContainerPath] = struct{}{}
			}
		}
	}
}

func applyTemplateResources(resourceIn *types.Resource, resourceOut *types.Resource) {
	if resourceIn == nil {
		return
	}
	if resourceOut == nil {
		resourceOut = &types.Resource{}
	}
	if resourceIn.Cpu != "" {
		resourceOut.Cpu = resourceIn.Cpu
	}
	if resourceIn.Mem != "" {
		resourceOut.Mem = resourceIn.Mem
	}
	if resourceIn.Limit != nil {
		resourceOut.Limit = resourceIn.Limit
	}
}

func applyTemplateImageSpec(imageSpecIn *types.ImageSpec, imageSpecOut *types.ImageSpec) {
	if imageSpecIn == nil {
		return
	}
	if imageSpecOut == nil {

		return
	}
	if imageSpecOut.StorageMedia == "" {

		imageSpecOut.StorageMedia = imageSpecIn.StorageMedia
	}

	if imageSpecIn.Image != "" {
		imageSpecOut.Image = imageSpecIn.Image
	}
	if imageSpecIn.Token != "" {
		imageSpecOut.Token = imageSpecIn.Token
	}
	if imageSpecIn.Name != "" {
		imageSpecOut.Name = imageSpecIn.Name
	}
	if imageSpecIn.Annotations != nil {
		if imageSpecOut.Annotations == nil {
			imageSpecOut.Annotations = make(map[string]string)
		}
		maps.Copy(imageSpecOut.Annotations, imageSpecIn.Annotations)
	}
}

// CubeAPI uses two simple UUIDs. A post-revocation snapshot can still
// contain the value even though its network policy no longer names it.
var credentialPlaceholder = regexp.MustCompile(`^cube_ph_[0-9a-f]{64}$`)

// Snapshot environments are defaults, never authority to restore credentials.
// For a memory restore, envd merges /init into its existing environment:
// omitting a key would silently retain the captured placeholder. Explicit
// overrides (including verified live fork bindings) are applied afterwards.
func snapshotEnvironment(tpl *types.CreateCubeSandboxReq, restoreMemory bool) map[string]string {
	env := maps.Clone(tpl.CreateTimeEnvVars)
	clearPlaceholder := func(name string) {
		if restoreMemory {
			env[name] = ""
		} else {
			delete(env, name)
		}
	}
	for name, value := range env {
		if credentialPlaceholder.MatchString(value) {
			clearPlaceholder(name)
		}
	}
	if cfg := tpl.CubeNetworkConfig; cfg != nil {
		for _, c := range cfg.Credentials {
			if c.GetPlaceholder() != "" && env[c.Name] == c.Placeholder {
				clearPlaceholder(c.Name)
			}
		}
	}
	return env
}

// applySnapshotTemplateAnnotationsAndLabels preserves the placement-selected
// shim while copying the saved snapshot request. Static operator configuration
// uses the ordinary merge and keeps its component override precedence.
//
// The saved request carries the source sandbox's labels, its user metadata
// included. When the create request brings user metadata, the new sandbox
// gets exactly that metadata: none of the source's is kept, and Cube's own
// labels still come from the snapshot (a request cannot override them). A
// request without user metadata keeps inheriting the source's.
func applySnapshotTemplateAnnotationsAndLabels(reqIn, reqOut *types.CreateCubeSandboxReq) {
	key := constants.CubeAnnotationComponentCubeShimVersion
	selected, bound := reqOut.Annotations[key]
	requested := maps.Clone(reqOut.Labels)
	maps.DeleteFunc(requested, func(k, _ string) bool { return !webhook.IsUserMetadataKey(k) })
	// Snapshot memory contains the source environment. Preserve those values
	// for matching memory restores and later cold starts, while explicit new
	// values (including empty strings) take precedence. Never mutate the source.
	if len(reqIn.CreateTimeEnvVars) > 0 {
		envs := snapshotEnvironment(reqIn, snapshotmode.Normalize(reqOut.SnapshotMode).HasMemory())
		maps.Copy(envs, reqOut.CreateTimeEnvVars)
		reqOut.CreateTimeEnvVars = envs
	}
	applyTemplateAnnotationsAndLabels(reqIn, reqOut)
	// The node annotation is rebuilt from the merged environment.
	delete(reqOut.Annotations, constants.CubeAnnotationCreateTimeEnvVars)
	delete(reqOut.Annotations, key)
	if bound {
		reqOut.Annotations[key] = selected
	}
	if len(requested) > 0 {
		maps.DeleteFunc(reqOut.Labels, func(k, _ string) bool { return webhook.IsUserMetadataKey(k) })
		maps.Copy(reqOut.Labels, requested)
	}
}

//go:noinline
func applyTemplateAnnotationsAndLabels(reqIn *types.CreateCubeSandboxReq, reqOut *types.CreateCubeSandboxReq) {
	sandbox.StripUntrustedRuntimeCAAnnotations(reqOut)
	if reqIn.Annotations != nil {
		if reqOut.Annotations == nil {
			reqOut.Annotations = make(map[string]string)
		}
		for k, v := range reqIn.Annotations {
			if k == constants.AnnotationsNetID {
				if _, ok := reqOut.Annotations[constants.AnnotationsNetID]; ok {

					continue
				}
			}
			reqOut.Annotations[k] = v
		}
	}

	if reqIn.Labels != nil {
		if reqOut.Labels == nil {
			reqOut.Labels = make(map[string]string)
		}
		maps.Copy(reqOut.Labels, reqIn.Labels)
	}
	if v := strings.TrimSpace(reqOut.Annotations[constants.CubeAnnotationComponentEnvdVersion]); v != "" {
		if reqOut.Labels == nil {
			reqOut.Labels = make(map[string]string)
		}
		reqOut.Labels[constants.CubeAnnotationComponentEnvdVersion] = v
	}
	// Mirror the alias onto labels so sandbox reads can promote it back.
	if v := strings.TrimSpace(reqOut.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]); v != "" {
		if reqOut.Labels == nil {
			reqOut.Labels = make(map[string]string)
		}
		reqOut.Labels[constants.CubeAnnotationAppSnapshotTemplateAlias] = v
	}
}

// Validate after combining the two policies: static injection can come
// from a template even when the request contains only dynamic credentials.
func mergeTemplateNetwork(template, req *types.CreateCubeSandboxReq) error {
	cfg := mergeCubeNetworkConfigs(template.CubeNetworkConfig, req.CubeNetworkConfig)
	if cfg != nil && len(cfg.Credentials) > 0 {
		for _, rule := range cfg.Rules {
			if rule != nil && rule.Action != nil && len(rule.Action.Inject) != 0 {
				return errors.New("network credentials cannot be combined with static injection after template merge")
			}
		}
	}
	req.CubeNetworkConfig = cfg
	return nil
}

func mergeCubeNetworkConfigs(templateCfg *types.CubeNetworkConfig, requestCfg *types.CubeNetworkConfig) *types.CubeNetworkConfig {
	switch {
	case templateCfg == nil:
		return cloneCubeNetworkConfig(requestCfg)
	case requestCfg == nil:
		out := cloneCubeNetworkConfig(templateCfg)
		out.Credentials = nil
		return out
	}

	out := cloneCubeNetworkConfig(templateCfg)
	// A template cannot lend its bindings to a new sandbox.
	out.Credentials = cubebox.CloneCredentials(requestCfg.Credentials)
	if requestCfg.AllowInternetAccess != nil {
		allowInternetAccess := *requestCfg.AllowInternetAccess
		out.AllowInternetAccess = &allowInternetAccess
	}
	// AllowPublicTraffic: per-create override wins over the template. Templates
	// rarely set this; the request side carries the user's explicit decision
	// (e2b SDK shape: network.allowPublicTraffic). Without this the request's
	// false would silently fall back to the template's (usually nil) value and
	// CubeProxy would never enforce the gate.
	if requestCfg.AllowPublicTraffic != nil {
		allowPublicTraffic := *requestCfg.AllowPublicTraffic
		out.AllowPublicTraffic = &allowPublicTraffic
	}
	if requestCfg.MaskRequestHost != nil {
		maskRequestHost := *requestCfg.MaskRequestHost
		out.MaskRequestHost = &maskRequestHost
	}
	if len(requestCfg.AllowOut) > 0 {
		out.AllowOut = appendUniqueCIDRs(out.AllowOut, requestCfg.AllowOut)
	}
	if len(requestCfg.DenyOut) > 0 {
		out.DenyOut = appendUniqueCIDRs(out.DenyOut, requestCfg.DenyOut)
	}
	if len(requestCfg.Rules) > 0 {
		out.Rules = mergeEgressRules(templateCfg.Rules, requestCfg.Rules)
	} else {
		out.Rules = cloneEgressRules(templateCfg.Rules)
	}
	return out
}

func cloneCubeNetworkConfig(in *types.CubeNetworkConfig) *types.CubeNetworkConfig {
	return in.DeepCopy()
}

// mergeEgressRules combines template + request rules. Because egress rules are
// first-match-wins, per-sandbox/request rules must come before template rules.
func mergeEgressRules(base []*types.EgressRule, extra []*types.EgressRule) []*types.EgressRule {
	if len(extra) == 0 {
		return cloneEgressRules(base)
	}
	if len(base) == 0 {
		return cloneEgressRules(extra)
	}

	out := make([]*types.EgressRule, 0, len(extra)+len(base))
	for _, r := range extra {
		if r == nil {
			continue
		}
		out = append(out, r.DeepCopy())
	}

	for _, r := range base {
		if r == nil {
			continue
		}
		out = append(out, r.DeepCopy())
	}
	return out
}

func cloneEgressRules(in []*types.EgressRule) []*types.EgressRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]*types.EgressRule, 0, len(in))
	for _, r := range in {
		out = append(out, r.DeepCopy())
	}
	return out
}

func appendUniqueCIDRs(base []string, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := append([]string(nil), base...)
	for _, cidr := range base {
		seen[cidr] = struct{}{}
	}
	for _, cidr := range extra {
		if cidr == "" {
			continue
		}
		if _, ok := seen[cidr]; ok {
			continue
		}
		seen[cidr] = struct{}{}
		out = append(out, cidr)
	}
	return out
}

func isContainerReqWhiteTag(tag string) bool {
	if config.GetConfig().ReqTemplateConf == nil || config.GetConfig().ReqTemplateConf.WhitelistReqTag == nil {
		return false
	}
	whitelistReqTag := config.GetConfig().ReqTemplateConf.WhitelistReqTag
	_, ok := whitelistReqTag[tag]
	return ok
}

//go:noinline
func dealCubeboxCreateReqWithTemplate(ctx context.Context, reqInOut *types.CreateCubeSandboxReq) (err error) {
	// Also cover the cold-start compatibility path that does not merge a template.
	sandbox.StripUntrustedRuntimeCAAnnotations(reqInOut)
	ctx, endTemplate := telemetry.Stage(ctx, telemetry.SpanCreateTemplate)
	defer func() { endTemplate(err) }()

	hasRootfsSize := strings.TrimSpace(reqInOut.RootfsSize) != ""
	if reqInOut.InstanceType != cubebox.InstanceType_cubebox.String() {
		if hasRootfsSize {
			return errors.New("rootfsSize is only supported for cubebox sandboxes created from TemplateCenter templates or snapshots")
		}
		return nil
	}
	constants.NormalizeAppSnapshotAnnotations(reqInOut.Annotations)

	templateID, hasTemplateID := reqInOut.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]

	if !hasTemplateID && config.GetConfig().Common.EnableAGSColdStartSwitch {
		if hasRootfsSize {
			return errors.New("rootfsSize is only supported for cubebox sandboxes created from TemplateCenter templates or snapshots")
		}
		if err := handleColdStartCompatibility(reqInOut); err != nil {
			return err
		}
		return sandbox.ValidateRestartLiveness(reqInOut)
	}

	var mergeErr error
	if constants.GetAppSnapshotVersion(reqInOut.Annotations) == templatecenter.DefaultTemplateVersion {
		// Fail-fast syntax/bounds check before any template/DB/Redis lookup.
		if hasRootfsSize {
			if _, err := sandbox.ParseRootfsSize(reqInOut.RootfsSize); err != nil {
				return err
			}
		}
		// Alias resolution: only on the template-center / v2 path. Resolving
		// before the version split would break non-v2 requests that carry a
		// non-prefixed legacy identifier — they'd hit the DB for alias lookup,
		// fail, and never reach dealCubeboxReqTemplateByLocalConfig.
		if hasTemplateID && templateID != "" {
			if resolved, err := templatecenter.ResolveTemplateIdentifier(ctx, templateID); err != nil {
				return fmt.Errorf("failed to resolve template identifier %q: %w", templateID, err)
			} else if resolved != "" && resolved != templateID {
				templateID = resolved
				reqInOut.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = templateID
			}
		}
		mergeErr = dealCubeboxCreateReqWithTemplateCenter(ctx, templateID, reqInOut)
	} else {
		if hasRootfsSize {
			return errors.New("rootfsSize is only supported for cubebox sandboxes created from TemplateCenter templates or snapshots")
		}
		mergeErr = dealCubeboxReqTemplateByLocalConfig(ctx, reqInOut)
	}
	if mergeErr != nil {
		return mergeErr
	}
	return sandbox.ValidateRestartLiveness(reqInOut)
}

func handleColdStartCompatibility(reqInOut *types.CreateCubeSandboxReq) error {

	if _, hasNetID := reqInOut.Annotations[constants.AnnotationsNetID]; hasNetID {
		return nil
	}

	if reqInOut.Annotations == nil {
		reqInOut.Annotations = make(map[string]string)
	}

	templateReq, err := getCubeboxReqTemplate()
	if err != nil {
		return fmt.Errorf("failed to unmarshal CubeBoxReqTemplate: %w", err)
	}
	netID, ok := templateReq.Annotations[constants.AnnotationsNetID]
	if !ok {
		return errors.New("netID is missing in CubeBoxReqTemplate")
	}
	reqInOut.Annotations[constants.AnnotationsNetID] = netID
	return nil
}

//go:noinline
func dealCubeboxCreateReqWithTemplateCenter(ctx context.Context, templateID string, reqInOut *types.CreateCubeSandboxReq) (err error) {
	start := time.Now()
	defer func() {
		templatecenter.ReportResolveMetric(ctx, time.Since(start))
	}()
	if templateID == "" {
		return errors.New("templateID is empty")
	}
	stageStart := time.Now()
	requestCtx, endRequest := telemetry.Stage(ctx, telemetry.SpanTemplateRequest,
		telemetry.Str(telemetry.AttrTemplateID, templateID))
	templateReq, err := templatecenter.GetTemplateRequest(requestCtx, templateID)
	templatecenter.ReportResolveStageMetric(ctx, constants.ActionTemplateResolveRequest, time.Since(stageStart))
	endRequest(err)
	if err != nil {
		return fmt.Errorf("failed to get template param from store: %w", err)
	}
	constants.NormalizeAppSnapshotAnnotations(templateReq.Annotations)
	stageStart = time.Now()
	kindCtx, endKind := telemetry.Stage(ctx, telemetry.SpanTemplateKind,
		telemetry.Str(telemetry.AttrTemplateID, templateID))
	templateKind, err := templatecenter.GetTemplateKind(kindCtx, templateID)
	templatecenter.ReportResolveStageMetric(ctx, constants.ActionTemplateResolveKind, time.Since(stageStart))
	endKind(err)
	if err != nil {
		return fmt.Errorf("failed to resolve template kind: %w", err)
	}
	isSnapshot := strings.EqualFold(templateKind, templatecenter.TemplateKindSnapshot)
	isPauseSnapshot := strings.EqualFold(strings.TrimSpace(templateKind), pausesnap.KindPauseSnapshot)
	// For non-snapshot templates we already have the full baseline and backend,
	// so validate rootfsSize before paying for locality checks or replica binding.
	var resizePlan sandbox.RootfsResizePlan
	if !isSnapshot && !isPauseSnapshot {
		resizePlan, err = sandbox.ResolveRootfsResizePlan(
			templateReq,
			reqInOut.RootfsSize,
			0,
		)
		if err != nil {
			return err
		}
	}
	shared := sharedJFSTemplate(templateReq, templateKind)
	stageStart = time.Now()
	if shared || skipTemplateLocalityReady(ctx, templateID) {
		templatecenter.ReportResolveStageMetric(ctx, constants.ActionTemplateResolveLocality, time.Since(stageStart))
		telemetry.SetAttrs(ctx, telemetry.Bool(telemetry.AttrLocalitySkipped, true))
	} else {
		localityCtx, endLocality := telemetry.Stage(ctx, telemetry.SpanTemplateLocality,
			telemetry.Str(telemetry.AttrTemplateID, templateID))
		err = templatecenter.EnsureTemplateLocalityReady(localityCtx, templateID, reqInOut.InstanceType)
		templatecenter.ReportResolveStageMetric(ctx, constants.ActionTemplateResolveLocality, time.Since(stageStart))
		endLocality(err)
		if err != nil {
			return fmt.Errorf("template %s is not ready on any healthy node: %w", templateID, err)
		}
	}
	// Pause-produced snaps (Kind=pause_snapshot) are internal Resume artifacts:
	// invisible on Snapshot List/Info and not usable to create a new sandbox.
	if isPauseSnapshot {
		return fmt.Errorf("%w: %s", templatecenter.ErrSnapshotNotFound, templateID)
	}
	if resolved := templateResolveResultFromContext(ctx); resolved != nil {
		resolved.TemplateID = templateID
		resolved.Kind = templateKind
	}
	bindStart := time.Now()
	_, endBind := telemetry.Stage(ctx, telemetry.SpanTemplateBind,
		telemetry.Str(telemetry.AttrTemplateID, templateID))
	defer func() {
		templatecenter.ReportResolveStageMetric(ctx, constants.ActionTemplateResolveBind, time.Since(bindStart))
		endBind(err)
	}()
	if isSnapshot {
		pinToOrigin := snapshotRestoreHasRawHostMount(reqInOut, templateReq)
		var src *templatecenter.RestoreSource
		src, resizePlan, err = bindSnapshotCreateReplicaWithPlan(ctx, templateID, reqInOut, templateReq, pinToOrigin)
		if err != nil {
			return err
		}
		if src != nil && src.Mode.IsFsOnly() {
			// The package holds the rootfs only, so the template's recorded
			// external mounts cannot be honoured. Drop them; the caller's own
			// declarations are mounted on the guest by Cubelet.
			stripSnapshotExternalMounts(templateReq)
		} else if err := reconcileSnapshotPluginVolumes(templateID, reqInOut, templateReq); err != nil {
			return err
		}
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("getTemplateParam success:%s", sandbox.SafePrintCreateCubeSandboxReq(templateReq))
	} else {
		log.G(ctx).Infof("getTemplateParam success:template=%s %s", templateID, summarizeTemplateRequest(templateReq))
	}

	if strings.EqualFold(templateKind, templatecenter.TemplateKindSnapshot) {
		applySnapshotTemplateAnnotationsAndLabels(templateReq, reqInOut)
	} else {
		applyTemplateAnnotationsAndLabels(templateReq, reqInOut)
	}
	if reqInOut.Annotations == nil {
		reqInOut.Annotations = make(map[string]string)
	}
	delete(reqInOut.Annotations, constants.CubeAnnotationJFSTemplateVariantID)
	delete(reqInOut.Annotations, constants.CubeAnnotationJFSTemplateVariantPolicy)
	if policy := strings.TrimSpace(templateReq.Annotations[constants.CubeAnnotationJFSTemplateVariantPolicy]); policy != "" {
		reqInOut.Annotations[constants.CubeAnnotationJFSTemplateVariantPolicy] = policy
	}
	if err := templatecenter.InheritCreateBackendFromTemplate(reqInOut, templateReq); err != nil {
		return err
	}
	if !strings.EqualFold(templateKind, templatecenter.TemplateKindSnapshot) {
		if err := bindAppSnapshotTemplateReplica(ctx, templateID, reqInOut, shared); err != nil {
			return err
		}
	}
	if err := mergeTemplateNetwork(templateReq, reqInOut); err != nil {
		return err
	}

	reqInOut.Volumes = append(reqInOut.Volumes, templateReq.Volumes...)

	requestedRes := requestedSandboxResources(reqInOut)
	for i, templateCtr := range templateReq.Containers {
		if len(reqInOut.Containers) <= i {

			reqInOut.Containers = append(reqInOut.Containers, templateCtr)
			continue
		}
		if err := applyTemplateToContainer(reqInOut.Containers[i], templateCtr, i); err != nil {
			return err
		}
	}
	if err := applySandboxResourceOverride(templateReq, reqInOut, requestedRes); err != nil {
		return err
	}
	resizePlan.ApplyTo(reqInOut)
	if templateReq.NetworkType != "" {
		reqInOut.NetworkType = templateReq.NetworkType
	}
	if templateReq.RuntimeHandler != "" {
		reqInOut.RuntimeHandler = templateReq.RuntimeHandler
	}
	if templateReq.Namespace != "" {
		reqInOut.Namespace = templateReq.Namespace
	}
	if reqInOut.Labels == nil {
		reqInOut.Labels = map[string]string{}
	}
	if reqInOut.Annotations != nil && reqInOut.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "" {
		reqInOut.Labels[constants.CubeAnnotationAppSnapshotTemplateID] = reqInOut.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
	}
	sandbox.CopyTemplateRestartFields(templateReq, reqInOut)
	if log.IsDebug() {
		log.G(ctx).Debugf("dealCubeboxCreateReqWithTemplateCenter success:%s", sandbox.SafePrintCreateCubeSandboxReq(reqInOut))
	} else {
		log.G(ctx).Infof("dealCubeboxCreateReqWithTemplateCenter success:template=%s %s", templateID, summarizeTemplateRequest(reqInOut))
	}
	return nil
}

type snapshotPluginVolumeMount struct {
	Name          string `json:"name"`
	ContainerPath string `json:"container_path"`
	Readonly      bool   `json:"readonly,omitempty"`
}

// reconcileSnapshotPluginVolumes lets E2B clients re-send the volumeMounts a
// snapshot already carries. The snapshot's memory image has the mounts baked
// in, so the request must match them exactly; identical declarations are
// dropped from the request so each volume is declared once after the
// template merge, and any difference is rejected instead of silently ignored.
func reconcileSnapshotPluginVolumes(snapshotID string, req, templateReq *types.CreateCubeSandboxReq) error {
	if req == nil || templateReq == nil {
		return nil
	}
	snapshotMounts, err := parseSnapshotPluginVolumeMounts(templateReq.Annotations[sandbox.AnnotationPluginVolumeMounts])
	if err != nil {
		return fmt.Errorf("snapshot %s: parse stored plugin-volume-mounts: %w", snapshotID, err)
	}
	if len(snapshotMounts) == 0 {
		return nil
	}
	requestMounts, err := parseSnapshotPluginVolumeMounts(req.Annotations[sandbox.AnnotationPluginVolumeMounts])
	if err != nil {
		return fmt.Errorf("parse plugin-volume-mounts: %w", err)
	}
	if len(requestMounts) == 0 {
		return nil
	}
	if !maps.Equal(snapshotMounts, requestMounts) {
		return fmt.Errorf("snapshot %s: volumeMounts must match the snapshot's volume mounts when restoring (snapshot=%s, request=%s)",
			snapshotID, describeSnapshotPluginVolumeMounts(snapshotMounts), describeSnapshotPluginVolumeMounts(requestMounts))
	}
	kept := req.Volumes[:0]
	for _, volume := range req.Volumes {
		if volume != nil {
			if _, ok := snapshotMounts[strings.TrimSpace(volume.Name)]; ok {
				continue
			}
		}
		kept = append(kept, volume)
	}
	req.Volumes = kept
	delete(req.Annotations, sandbox.AnnotationPluginVolumeMounts)
	return nil
}

// externalVolumeNames lists the volumes in req that a filesystem-only package
// does not carry: plugin volumes (declared by the plugin-volume-mounts
// annotation, by an explicit plugin source, or by having no source at all) and
// raw host directories.
//
// Sandbox-local sources (emptyDir, sandboxPath, image) stay: they belong to the
// sandbox spec rather than to a node, and the rootfs scratch volume every create
// carries is one of them. They are not a promise that a caller can add a new
// mount this way -- the create API only accepts names that resolve to volumes.
func externalVolumeNames(req *types.CreateCubeSandboxReq) []string {
	if req == nil {
		return nil
	}
	declared := map[string]struct{}{}
	if mounts, err := parseSnapshotPluginVolumeMounts(req.Annotations[sandbox.AnnotationPluginVolumeMounts]); err == nil {
		for name := range mounts {
			declared[name] = struct{}{}
		}
	}
	seen := map[string]struct{}{}
	var names []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, volume := range req.Volumes {
		if volume == nil {
			continue
		}
		name := strings.TrimSpace(volume.Name)
		source := volume.VolumeSource
		if source == nil || source.PluginVolume != nil || source.HostDirVolumeSources != nil {
			add(name)
			continue
		}
		if _, ok := declared[name]; ok {
			add(name)
		}
	}
	// A mount declared by the annotation but missing from Volumes still leaves a
	// container reference behind; name it so the strip can drop that reference.
	for name := range declared {
		add(name)
	}
	slices.Sort(names)
	return names
}

// stripSnapshotExternalMounts removes every external mount the origin sandbox
// recorded from a filesystem-only template: the volumes, the container mounts
// that reference them, and the annotations that would inject them again. Doing
// all three keeps the merged request free of dangling mount references.
//
// Only the template side is touched; mounts the caller declares are honoured by
// Cubelet.
func stripSnapshotExternalMounts(templateReq *types.CreateCubeSandboxReq) {
	if templateReq == nil {
		return
	}
	drop := map[string]struct{}{}
	for _, name := range externalVolumeNames(templateReq) {
		drop[name] = struct{}{}
	}
	if len(drop) > 0 {
		kept := templateReq.Volumes[:0]
		for _, volume := range templateReq.Volumes {
			if volume != nil {
				if _, ok := drop[strings.TrimSpace(volume.Name)]; ok {
					continue
				}
			}
			kept = append(kept, volume)
		}
		templateReq.Volumes = kept

		for _, ctr := range templateReq.Containers {
			if ctr == nil {
				continue
			}
			keptMounts := ctr.VolumeMounts[:0]
			for _, mount := range ctr.VolumeMounts {
				if mount != nil {
					if _, ok := drop[strings.TrimSpace(mount.GetName())]; ok {
						continue
					}
				}
				keptMounts = append(keptMounts, mount)
			}
			ctr.VolumeMounts = keptMounts
		}
	}
	delete(templateReq.Annotations, sandbox.AnnotationPluginVolumeMounts)
	delete(templateReq.Annotations, sandbox.AnnotationPluginVolumeSources)
	delete(templateReq.Annotations, sandbox.AnnotationHostDirMount)
}

func parseSnapshotPluginVolumeMounts(raw string) (map[string]snapshotPluginVolumeMount, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var entries []snapshotPluginVolumeMount
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, err
	}
	out := make(map[string]snapshotPluginVolumeMount, len(entries))
	for _, entry := range entries {
		entry.Name = strings.TrimSpace(entry.Name)
		entry.ContainerPath = filepath.Clean(entry.ContainerPath)
		if _, ok := out[entry.Name]; ok {
			return nil, fmt.Errorf("volume %q is duplicated", entry.Name)
		}
		out[entry.Name] = entry
	}
	return out, nil
}

func describeSnapshotPluginVolumeMounts(mounts map[string]snapshotPluginVolumeMount) string {
	names := slices.Sorted(maps.Keys(mounts))
	parts := make([]string, 0, len(names))
	for _, name := range names {
		m := mounts[name]
		part := name + ":" + m.ContainerPath
		if m.Readonly {
			part += ":ro"
		}
		parts = append(parts, part)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func snapshotRestoreHasRawHostMount(req, templateReq *types.CreateCubeSandboxReq) bool {
	return sandbox.CreateRequestHasHostMount(req) ||
		sandbox.CreateRequestHasHostMount(templateReq)
}

func skipTemplateLocalityReady(ctx context.Context, templateID string) bool {
	src, err := getSnapshotRestoreSourceFn(ctx, templateID)
	if err != nil || src == nil {
		return false
	}
	return restoreplace.CanCrossNode(src.Backend, src.RemoteStatus)
}

func constrainSnapshotCreateScope(ctx context.Context, snapshotID string, reqInOut *types.CreateCubeSandboxReq) error {
	readyScope, err := resolveSnapshotReadyNodeScopeFn(ctx, snapshotID)
	if err != nil {
		return fmt.Errorf("snapshot %s has no ready local replica scope: %w", snapshotID, err)
	}
	scopeSet := make(map[string]struct{}, len(readyScope))
	for _, item := range readyScope {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		scopeSet[item] = struct{}{}
	}
	if len(reqInOut.DistributionScope) == 0 {
		reqInOut.DistributionScope = readyScope
		return nil
	}
	filtered := make([]string, 0, len(reqInOut.DistributionScope))
	for _, item := range reqInOut.DistributionScope {
		item = strings.TrimSpace(item)
		if _, ok := scopeSet[item]; ok {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == 0 {
		return fmt.Errorf("snapshot %s is only ready on nodes %v, requested distribution_scope=%v", snapshotID, readyScope, reqInOut.DistributionScope)
	}
	reqInOut.DistributionScope = filtered
	return nil
}

// bindSnapshotCreateReplica selects a node to host a new sandbox restored
// from snapshot and stamps only the logical id annotations onto the request.
//
// v4 contract: master MUST NOT carry physical volume references for
// snapshots. cubelet resolves memory_vol/rootfs_vol from its local catalog
// keyed by RuntimeSnapshotID. The legacy memory_vol/memory_dev annotation
// keys are explicitly deleted so any stale value supplied by the caller
// cannot reach the cubelet.
func bindSnapshotCreateReplica(ctx context.Context, snapshotID string, reqInOut *types.CreateCubeSandboxReq) error {
	return bindSnapshotCreateReplicaWithHostMount(
		ctx,
		snapshotID,
		reqInOut,
		sandbox.CreateRequestHasHostMount(reqInOut),
	)
}

func bindSnapshotCreateReplicaWithHostMount(ctx context.Context, snapshotID string, reqInOut *types.CreateCubeSandboxReq, pinToOrigin bool) error {
	_, err := bindSnapshotCreateReplicaForCreate(ctx, snapshotID, reqInOut, nil, pinToOrigin)
	return err
}

// bindSnapshotCreateReplicaForCreate places the sandbox and returns the
// restore source it used; nil on the legacy local fallback. A filesystem-only
// source is never pinned to its origin.
func bindSnapshotCreateReplicaForCreate(ctx context.Context, snapshotID string, reqInOut, templateReq *types.CreateCubeSandboxReq, pinToOrigin bool) (*templatecenter.RestoreSource, error) {
	src, _, err := bindSnapshotCreateReplicaWithPlan(ctx, snapshotID, reqInOut, templateReq, pinToOrigin)
	return src, err
}

// bindSnapshotCreateReplicaWithPlan validates rootfsSize once against the
// snapshot restore source (before placement), places the sandbox, and returns
// both the restore source and the resolved resize plan for final application.
func bindSnapshotCreateReplicaWithPlan(ctx context.Context, snapshotID string, reqInOut, templateReq *types.CreateCubeSandboxReq, pinToOrigin bool) (*templatecenter.RestoreSource, sandbox.RootfsResizePlan, error) {
	delete(reqInOut.Annotations, constants.CubeAnnotationComponentCubeShimVersion)
	if err := ensureSnapshotReadyForNewUseFn(ctx, snapshotID); err != nil {
		return nil, sandbox.RootfsResizePlan{}, err
	}
	if src, err := getSnapshotRestoreSourceFn(ctx, snapshotID); err == nil && src != nil {
		// The package carries no memory or mounts; the caller re-declares them,
		// so the origin node is not a dependency.
		if src.Mode.IsFsOnly() {
			pinToOrigin = false
		}
		resizePlan, err := sandbox.ResolveRootfsResizePlan(
			templateReq,
			reqInOut.RootfsSize,
			src.RootfsSizeBytesAtSnapshot,
		)
		if err != nil {
			return nil, sandbox.RootfsResizePlan{}, err
		}
		if src.Mode.IsFsOnly() && resizePlan.NeedsResize() {
			return nil, sandbox.RootfsResizePlan{}, errors.New("rootfsSize resize is not supported when creating from a filesystem-only snapshot")
		}
		return src, resizePlan, bindSnapshotCreateReplicaWithPlacement(ctx, snapshotID, reqInOut, templateReq, src, resizePlan, pinToOrigin)
	} else if err != nil && !errors.Is(err, templatecenter.ErrSnapshotNotFound) &&
		!errors.Is(err, templatecenter.ErrTemplateStoreNotInitialized) {
		return nil, sandbox.RootfsResizePlan{}, err
	}
	if pinToOrigin {
		return nil, sandbox.RootfsResizePlan{}, fmt.Errorf("snapshot %s with host mount requires origin restore metadata", snapshotID)
	}
	resizePlan, err := sandbox.ResolveRootfsResizePlan(
		templateReq,
		reqInOut.RootfsSize,
		0,
	)
	if err != nil {
		return nil, sandbox.RootfsResizePlan{}, err
	}
	return nil, resizePlan, bindSnapshotCreateReplicaLocal(ctx, snapshotID, reqInOut)
}

// fromSnapshotPlacement pins FromSnap to the snapshot origin unless the
// package is shared-remote-ready and may leave that node. XFS and not-ready
// shared backends must not call Decide: after a Master restart the heartbeat
// cache is empty and Decide would fail even though the snapshot row already
// has OriginNodeIP.
func fromSnapshotPlacement(ctx context.Context, snapshotID string, reqInOut *types.CreateCubeSandboxReq, src *templatecenter.RestoreSource, instanceType string, reqRes *selctx.RequestResource, pinToOrigin bool) (*restoreplace.Placement, error) {
	if src == nil {
		return nil, fmt.Errorf("snapshot %s: restore source is nil", snapshotID)
	}
	if !restoreplace.CanCrossNode(src.Backend, src.RemoteStatus) {
		home := &restoreplace.Placement{
			NodeID: strings.TrimSpace(src.OriginNodeID),
			NodeIP: localcache.ResolveNodeIP(src.OriginNodeID, strings.TrimSpace(src.OriginNodeIP)),
		}
		if home.NodeID == "" && home.NodeIP == "" {
			return nil, fmt.Errorf("snapshot %s: origin node unknown and snapshot cannot restore cross-node", snapshotID)
		}
		return home, nil
	}
	requestedScope := []string(nil)
	if reqInOut != nil {
		requestedScope = append([]string(nil), reqInOut.DistributionScope...)
	}
	kind := restoreplace.MemoryRestore
	if src.Mode.IsFsOnly() {
		kind = restoreplace.FilesystemColdBoot
	}
	return decideRestorePlacementFn(ctx, restoreplace.Input{
		SourceMachineType:   nodemeta.ResolveSourceMachineType(src.OriginNodeID, src.OriginNodeIP, src.OriginMachineType),
		SnapshotID:          src.SnapshotID,
		Backend:             src.Backend,
		RemoteStatus:        src.RemoteStatus,
		OriginNodeID:        src.OriginNodeID,
		OriginNodeIP:        src.OriginNodeIP,
		OriginHostFactsJSON: src.OriginHostFactsJSON,
		InstanceType:        instanceType,
		ReqRes:              reqRes,
		RequestedScope:      requestedScope,
		PinToOrigin:         pinToOrigin,
		Kind:                kind,
	})
}

func bindSnapshotCreateReplicaWithPlacement(ctx context.Context, snapshotID string, reqInOut, templateReq *types.CreateCubeSandboxReq, src *templatecenter.RestoreSource, resizePlan sandbox.RootfsResizePlan, pinToOrigin bool) error {
	effectiveReq, err := effectiveRequestForSnapshotPlacement(templateReq, reqInOut, resizePlan)
	if err != nil {
		return err
	}
	var reqRes *selctx.RequestResource
	if r, err := sandbox.RequestResources(effectiveReq); err == nil {
		reqRes = r
	} else if templateReq != nil {
		return err
	}
	instanceType := strings.TrimSpace(reqInOut.InstanceType)
	if instanceType == "" {
		instanceType = src.InstanceType
	}
	placement, err := fromSnapshotPlacement(ctx, snapshotID, reqInOut, src, instanceType, reqRes, pinToOrigin)
	if err != nil {
		return err
	}
	if placement == nil || (strings.TrimSpace(placement.NodeID) == "" && strings.TrimSpace(placement.NodeIP) == "") {
		return fmt.Errorf("snapshot %s: restore placement returned no node", snapshotID)
	}

	selectedNodeID := strings.TrimSpace(placement.NodeID)
	if selectedNodeID == "" {
		selectedNodeID = strings.TrimSpace(placement.NodeIP)
	}
	reqInOut.DistributionScope = []string{selectedNodeID}
	reqInOut.SnapshotMode = src.Mode.String()

	if reqInOut.Annotations == nil {
		reqInOut.Annotations = map[string]string{}
	}
	reqInOut.Annotations[constants.CubeAnnotationRuntimeSnapshotID] = strings.TrimSpace(snapshotID)
	reqInOut.Annotations[constants.CubeAnnotationRuntimeSnapshotAttachedAt] = time.Now().UTC().Format(time.RFC3339Nano)
	if b := strings.TrimSpace(src.Backend); b != "" {
		reqInOut.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
	if placement.CrossNode {
		reqInOut.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal] = "true"
		if resolved := templateResolveResultFromContext(ctx); resolved != nil {
			resolved.ChosenReplica = templatecenter.ReplicaStatus{
				NodeID:       placement.NodeID,
				NodeIP:       placement.NodeIP,
				InstanceType: instanceType,
				Status:       templatecenter.ReplicaStatusReady,
				Phase:        templatecenter.ReplicaPhaseReady,
			}
			resolved.HasChosenReplica = true
		}
		log.G(ctx).Infof("from-snapshot create: cross-node snapshot=%s origin=%s target=%s/%s",
			snapshotID, src.OriginNodeID, placement.NodeID, placement.NodeIP)
		return nil
	}

	replica, err := resolveSnapshotReadyReplicaFn(ctx, snapshotID, selectedNodeID)
	if err != nil {
		// Origin was chosen by placement; still stamp runtime annotations even
		// if the replica cache is cold.
		log.G(ctx).Warnf("from-snapshot create: origin replica lookup failed snapshot=%s node=%s: %v",
			snapshotID, selectedNodeID, err)
		return nil
	}
	if resolved := templateResolveResultFromContext(ctx); resolved != nil {
		resolved.ChosenReplica = replica
		resolved.HasChosenReplica = true
	}
	injectReplicaComponentVersionAnnotations(reqInOut.Annotations, replica)
	return nil
}

// bindSnapshotCreateReplicaLocal is the origin-only pin used when the snapshot
// row is unavailable (tests / pre-migration). It does not attempt cross-node.
func bindSnapshotCreateReplicaLocal(ctx context.Context, snapshotID string, reqInOut *types.CreateCubeSandboxReq) error {
	if err := constrainSnapshotCreateScope(ctx, snapshotID, reqInOut); err != nil {
		return err
	}
	preferredNodeID := preferredDistributionNodeID(reqInOut)
	replica, err := resolveSnapshotReadyReplicaFn(ctx, snapshotID, preferredNodeID)
	if err != nil {
		return fmt.Errorf("snapshot %s has no bindable ready replica: %w", snapshotID, err)
	}
	if resolved := templateResolveResultFromContext(ctx); resolved != nil {
		resolved.ChosenReplica = replica
		resolved.HasChosenReplica = true
	}
	selectedNodeID := strings.TrimSpace(replica.NodeID)
	if selectedNodeID == "" {
		selectedNodeID = preferredNodeID
	}
	if selectedNodeID != "" {
		reqInOut.DistributionScope = []string{selectedNodeID}
	}
	if reqInOut.Annotations == nil {
		reqInOut.Annotations = map[string]string{}
	}
	reqInOut.Annotations[constants.CubeAnnotationRuntimeSnapshotID] = strings.TrimSpace(snapshotID)
	reqInOut.Annotations[constants.CubeAnnotationRuntimeSnapshotAttachedAt] = time.Now().UTC().Format(time.RFC3339Nano)
	injectReplicaComponentVersionAnnotations(reqInOut.Annotations, replica)
	return nil
}

// bindAppSnapshotTemplateReplica verifies a template has a ready replica and
// marks shared-remote templates as non-local. Per-node / per-variant component
// versions are injected after scheduling selects the target host.
func bindAppSnapshotTemplateReplica(ctx context.Context, templateID string, reqInOut *types.CreateCubeSandboxReq, shared bool) error {
	preferredNodeID := preferredDistributionNodeID(reqInOut)
	if shared {
		preferredNodeID = ""
	}
	if _, err := resolveTemplateReadyReplicaFn(ctx, templateID, preferredNodeID); err != nil {
		return fmt.Errorf("template %s has no bindable ready replica: %w", templateID, err)
	}
	if reqInOut.Annotations == nil {
		reqInOut.Annotations = map[string]string{}
	}
	if shared {
		compatibleScope, scoped, err := resolveSharedCommittedTemplateScopeFn(ctx, templateID, reqInOut.InstanceType, reqInOut.DistributionScope)
		if err != nil {
			return err
		}
		if scoped {
			reqInOut.DistributionScope = compatibleScope
		}
		reqInOut.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal] = "true"
	}
	return nil
}

// sharedJFSTemplate reports whether templateReq is an AppSnapshot template
// stored on a backend whose template objects live in the remote tree every
// node mounts (jfs, cubestor): built once, then readable from any node. User
// snapshots keep their own cross-node rules.
func sharedJFSTemplate(templateReq *types.CreateCubeSandboxReq, kind string) bool {
	if templateReq == nil || strings.EqualFold(kind, templatecenter.TemplateKindSnapshot) {
		return false
	}
	backend := templateReq.Backend
	if strings.TrimSpace(backend) == "" && templateReq.Annotations != nil {
		backend = templateReq.Annotations[constants.CubeAnnotationStorageBackend]
	}
	return constants.IsSharedRemoteBackend(backend)
}

func injectReplicaComponentVersionAnnotations(annotations map[string]string, replica templatecenter.ReplicaStatus) {
	if annotations == nil {
		return
	}
	set := func(key, ver string) {
		ver = strings.TrimSpace(ver)
		if ver == "" {
			return
		}
		if strings.TrimSpace(annotations[key]) == "" {
			annotations[key] = ver
		}
	}
	set(constants.CubeAnnotationComponentCubeImageVersion, replica.GuestImageVersion)
	set(constants.CubeAnnotationComponentCubeAgentVersion, replica.AgentVersion)
	set(constants.CubeAnnotationComponentCubeKernelVersion, replica.KernelVersion)
	// Snapshot callers clear untrusted shim pins before selecting a replica.
	// Ordinary templates keep the operator pin merged into the request.
	set(constants.CubeAnnotationComponentCubeShimVersion, replica.ShimVersion)
}

func preferredDistributionNodeID(req *types.CreateCubeSandboxReq) string {
	if req == nil || len(req.DistributionScope) == 0 {
		return ""
	}
	return strings.TrimSpace(req.DistributionScope[0])
}

func summarizeTemplateRequest(req *types.CreateCubeSandboxReq) string {
	if req == nil {
		return "request=nil"
	}
	return fmt.Sprintf(
		"containers=%d volumes=%d labels=%d annotations=%d network=%s runtime=%s namespace=%s cube_network_config=%s",
		len(req.Containers),
		len(req.Volumes),
		len(req.Labels),
		len(req.Annotations),
		req.NetworkType,
		req.RuntimeHandler,
		req.Namespace,
		formatCubeNetworkConfigSummary(req.CubeNetworkConfig),
	)
}

func formatCubeNetworkConfigSummary(cfg *types.CubeNetworkConfig) string {
	if cfg == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	allowInternetAccess := "default(true)"
	if cfg.AllowInternetAccess != nil {
		allowInternetAccess = fmt.Sprintf("%t", *cfg.AllowInternetAccess)
	}
	return fmt.Sprintf("allow_internet_access=%s allow_out=%v deny_out=%v rules=%d", allowInternetAccess, cfg.AllowOut, cfg.DenyOut, len(cfg.Rules))
}

func dealVolumeTemplate(volumes []*types.Volume, templateVolumes []*types.Volume) {
	for _, v := range volumes {
		if v == nil || v.VolumeSource == nil || v.VolumeSource.EmptyDir == nil {
			continue
		}
		if v.Name != "" || v.VolumeSource.EmptyDir.Medium != 0 {
			continue
		}
		templateV := getTemplateVolumes(v.VolumeSource.EmptyDir, templateVolumes)
		if templateV == nil || templateV.VolumeSource == nil || templateV.VolumeSource.EmptyDir == nil {
			continue
		}
		v.Name = templateV.Name
		v.VolumeSource.EmptyDir.Medium = templateV.VolumeSource.EmptyDir.Medium
	}
}

func getTemplateVolumes(sourceVolume interface{}, templateVolumes []*types.Volume) *types.Volume {
	for _, templateVolume := range templateVolumes {
		if templateVolume == nil || templateVolume.VolumeSource == nil {
			continue
		}
		templateSource := templateVolume.VolumeSource
		switch v := sourceVolume.(type) {
		case *types.EmptyDirVolumeSource:
			if v != nil && templateSource.EmptyDir != nil {
				return templateVolume
			}
		case *types.HostDirVolumeSources:
			if v != nil && templateSource.HostDirVolumeSources != nil {
				return templateVolume
			}
		case *types.SandboxPathVolumeSource:
			if v != nil && templateSource.SandboxPath != nil {
				return templateVolume
			}
		}
	}
	return nil
}
