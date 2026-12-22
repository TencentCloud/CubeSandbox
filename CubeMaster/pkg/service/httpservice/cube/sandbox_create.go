// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const AttrCreateMode = "cube.create.mode"

func createMode(req *types.CreateCubeSandboxReq) string {
	ann := req.Annotations
	switch {
	case ann[constants.CubeAnnotationPauseSnapshotID] != "":
		return "pause_resume"
	case ann[constants.CubeAnnotationRuntimeSnapshotID] != "":
		return "snapshot"
	case ann[constants.CubeAnnotationAppSnapshotTemplateID] != "":
		return "template"
	default:
		return "local_config"
	}
}

var (
	createSandboxDealCubeboxCreateReqWithTemplateFn = dealCubeboxCreateReqWithTemplate
	createSandboxRunFn                              = sandbox.CreateSandbox
	createSandboxGetTemplateKindFn                  = templatecenter.GetTemplateKind
	createSandboxRegisterRuntimeRefFn               = templatecenter.RegisterSnapshotRuntimeRefForCreatedSandbox
	createSandboxRegisterRuntimeRefWithReplicaFn    = templatecenter.RegisterSnapshotRuntimeRefForCreatedSandboxWithReplica
	createSandboxPromoteReservedSnapshotRefFn       = templatecenter.PromoteReservedSnapshotCreate
	createSandboxCheckNameFn                        = checkSandboxNameAvailable
)

// checkSandboxNameAvailable fails fast when the requested stable routing
// name (issue #2005) is already held by a live sandbox. The name_key unique
// index remains the concurrency backstop; this precheck only turns a DB
// duplicate-key error into a readable 409 before any node work starts.
func checkSandboxNameAvailable(ctx context.Context, name string) error {
	owner, err := sandboxspec.GetByName(ctx, name)
	if err != nil {
		if errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) {
			return nil
		}
		return fmt.Errorf("check sandbox name %q: %w", name, err)
	}
	return fmt.Errorf("%w: held by sandbox %s", sandboxspec.ErrSandboxNameInUse, owner.SandboxID)
}

func createSandbox(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	rt.RetCode = -1
	rsp := &types.Res{
		Ret: &types.Ret{
			RetCode: -1,
			RetMsg:  http.StatusText(http.StatusNotFound),
		},
	}

	req, err := constructCreateReq(r)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return rsp
	}
	if err := rejectCallerSuppliedQos(req); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return rsp
	}
	rsp.RequestID = req.RequestID
	rt.RequestID = req.RequestID
	rt.InstanceType = req.InstanceType
	ctx := log.WithLogger(r.Context(), log.G(r.Context()).WithFields(map[string]any{
		"RequestId":    req.RequestID,
		"InstanceType": req.InstanceType,
	}))
	// Optional stable routing name (issue #2005): validate the shape, then
	// claim-check against live specs. Conflict maps to 409 semantics; see
	// docs/guide/https-and-domain.md once the name-routing section lands.
	if name := strings.TrimSpace(req.Name); name != "" {
		if err := sandbox.ValidateSandboxName(name); err != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			rsp.Ret.RetMsg = err.Error()
			rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
			return rsp
		}
		if err := createSandboxCheckNameFn(ctx, name); err != nil {
			retCode := int(errorcode.ErrorCode_DBError)
			if errors.Is(err, sandboxspec.ErrSandboxNameInUse) {
				retCode = int(errorcode.ErrorCode_Conflict)
			}
			rsp.Ret.RetCode = retCode
			rsp.Ret.RetMsg = err.Error()
			rt.RetCode = int64(retCode)
			log.G(ctx).Error(err)
			return rsp
		}
	}
	resolveResult := &templateResolveResult{}
	ctx = withTemplateResolveResult(ctx, resolveResult)
	var metadata webhook.LifecycleFields
	if sandbox.WebhooksEnabledFor(webhook.TypeCreated) || sandbox.WebhooksEnabledFor(webhook.TypeResumed) {
		metadata = webhook.UserMetadata(req.Labels)
	}

	ctx, createSpan := telemetry.StartSpan(ctx, telemetry.SpanCreate,
		telemetry.Str(telemetry.AttrRequestID, req.RequestID),
		telemetry.Str(telemetry.AttrInstanceType, req.InstanceType),
	)

	defer func() {
		createSpan.SetAttrs(
			telemetry.Str(telemetry.AttrTemplateID, req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]),
			telemetry.Str(AttrCreateMode, createMode(req)),
		)
		createSpan.EndCode(int(rt.RetCode))
	}()

	if err := createSandboxDealCubeboxCreateReqWithTemplateFn(ctx, req); err != nil {
		retCode := snapshotErrorCode(err)
		rsp.Ret.RetCode = retCode
		rsp.Ret.RetMsg = err.Error()
		rt.RetCode = int64(retCode)
		log.G(ctx).Error(err)
		return rsp
	}

	ctx, err = runInsReq2Affinity(ctx, req)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		log.G(ctx).Error(err)
		return rsp
	}
	if err := reserveCreatedSandboxRuntimeRef(ctx, req); err != nil {
		rsp.Ret.RetCode = snapshotErrorCode(err)
		rsp.Ret.RetMsg = err.Error()
		rt.RetCode = int64(rsp.Ret.RetCode)
		return rsp
	}
	ret := createSandboxRunFn(ctx, req)
	releaseUndispatchedSnapshotCreate(ctx, req, ret)
	if ret != nil && ret.Ret != nil && ret.Ret.RetCode == int(errorcode.ErrorCode_Success) {
		createSpan.SetAttrs(
			telemetry.Str(telemetry.AttrSandboxID, ret.SandboxID),
			telemetry.Str(telemetry.AttrNodeID, ret.HostID),
		)
		if err := registerCreatedSandboxRuntimeRef(ctx, req, ret); err != nil {
			log.G(ctx).Warnf("register snapshot runtime ref after create failed: %v", err)
		}
		// Echo the envd version (propagated from the template annotation onto the
		// create request) back to the caller via the existing ext_info map, so
		// CubeAPI can surface it without an extra round-trip. Success branch only.
		if v := strings.TrimSpace(req.Annotations[constants.CubeAnnotationComponentEnvdVersion]); v != "" {
			if ret.ExtInfo == nil {
				ret.ExtInfo = make(map[string]string)
			}
			ret.ExtInfo[constants.CubeAnnotationComponentEnvdVersion] = v
		}
		// Echo the template alias so CubeAPI can report it without a round-trip.
		if v := strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]); v != "" {
			if ret.ExtInfo == nil {
				ret.ExtInfo = make(map[string]string)
			}
			ret.ExtInfo[constants.CubeAnnotationAppSnapshotTemplateAlias] = v
		}
		if sandbox.WebhooksEnabledFor(webhook.TypeCreated) || sandbox.WebhooksEnabledFor(webhook.TypeResumed) {
			sandbox.PublishCreatedSandbox(ctx, req, ret.SandboxID, resolveResult.TemplateID,
				strings.EqualFold(resolveResult.Kind, templatecenter.TemplateKindSnapshot), metadata)
		}
	}
	rt.RetCode = int64(ret.Ret.RetCode)
	return ret
}

func registerCreatedSandboxRuntimeRef(ctx context.Context, req *types.CreateCubeSandboxReq, ret *types.CreateCubeSandboxRes) (err error) {
	if req == nil || ret == nil {
		return nil
	}
	templateID := strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	if templateID == "" {
		return nil
	}
	// Reuse the kind / chosen replica that the synchronous template-resolve
	// phase already discovered (see dealCubeboxCreateReqWithTemplateCenter
	// + bindSnapshotCreateReplica) so the post-create path doesn't re-issue
	// a GetDefinition + ListReplicas round-trip per create.
	resolved := templateResolveResultFromContext(ctx)
	kind := ""
	if resolved != nil && strings.EqualFold(strings.TrimSpace(resolved.TemplateID), templateID) {
		kind = resolved.Kind
	}
	if kind == "" {
		var kindErr error
		kind, kindErr = createSandboxGetTemplateKindFn(ctx, templateID)
		if kindErr != nil {
			return kindErr
		}
	}
	if !strings.EqualFold(strings.TrimSpace(kind), templatecenter.TemplateKindSnapshot) {
		return nil
	}
	ctx, endRef := telemetry.Stage(ctx, telemetry.SpanRegisterRef,
		telemetry.Str(telemetry.AttrTemplateID, templateID))
	defer func() { endRef(err) }()
	if strings.TrimSpace(req.Annotations[constants.CubeAnnotationRuntimeSnapshotID]) == templateID &&
		strings.TrimSpace(req.Annotations[constants.CubeAnnotationDesiredSandboxID]) == ret.SandboxID {
		return createSandboxPromoteReservedSnapshotRefFn(ctx, templateID, ret.SandboxID, ret.HostID, ret.HostIP)
	}
	if resolved != nil && resolved.HasChosenReplica &&
		strings.EqualFold(strings.TrimSpace(resolved.TemplateID), templateID) {
		return createSandboxRegisterRuntimeRefWithReplicaFn(
			ctx, templateID, ret.SandboxID, ret.HostID, ret.HostIP, resolved.ChosenReplica,
		)
	}
	return createSandboxRegisterRuntimeRefFn(ctx, templateID, ret.SandboxID, ret.HostID, ret.HostIP)
}

func constructCreateReq(r *http.Request) (*types.CreateCubeSandboxReq, error) {
	req := &types.CreateCubeSandboxReq{}
	if err := common.GetBodyReq(r, req); err != nil {
		return nil, err
	}

	if req.Request == nil {
		return nil, errors.New("requestID is nil")
	}

	if req.Labels == nil {
		req.Labels = map[string]string{}
	}
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	// These bindings are derived by Master, never selected by a public caller.
	delete(req.Annotations, constants.CubeAnnotationRuntimeSnapshotID)
	delete(req.Annotations, constants.CubeAnnotationRuntimeSnapshotAttachedAt)
	delete(req.Annotations, constants.CubeAnnotationDesiredSandboxID)
	delete(req.Annotations, constants.CubeAnnotationVMMaxCPU)
	delete(req.Annotations, constants.CubeAnnotationVMMaxMemoryMB)
	delete(req.Annotations, constants.CubeAnnotationVMSnapshotCPU)
	delete(req.Annotations, constants.CubeAnnotationVMSnapshotMemoryMB)
	// Cross-node rebuild markers are Master-internal. A caller that could set
	// them would pick its own rootfs generation and forge restart counters.
	delete(req.Annotations, constants.CubeAnnotationRootfsGeneration)
	delete(req.Annotations, constants.CubeAnnotationRestoreRootfsOnly)
	// Snapshot mode is a property of the snapshot record, never client input.
	// Master's internal builders set it after this function returns.
	req.SnapshotMode = ""
	// The alias is server-derived from the template/snapshot display_name; drop
	// any client-supplied value so metadata cannot spoof create/get_info/list.
	delete(req.Labels, constants.CubeAnnotationAppSnapshotTemplateAlias)
	constants.NormalizeAppSnapshotAnnotations(req.Annotations)
	if req.InstanceType == "" {
		if req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "" {
			req.InstanceType = cubebox.InstanceType_cubebox.String()
		} else {
			req.InstanceType = cubebox.InstanceType_cubebox.String()
		}
	}
	if req.NetworkType == "" {
		req.NetworkType = cubebox.NetworkType_tap.String()
	}
	if templateID := req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]; templateID != "" {
		req.Labels[constants.CubeAnnotationAppSnapshotTemplateID] = templateID
	}
	req.Labels[constants.Caller] = getCaller(r)
	req.Labels[constants.CubeAnnotationsInsType] = req.InstanceType
	if req.Namespace == "" {
		req.Namespace = "default"
	}
	return req, nil
}

func dealAppWhitelistHook(ctx context.Context, req *types.CreateCubeSandboxReq) {
	_ = ctx
	_ = req
}
