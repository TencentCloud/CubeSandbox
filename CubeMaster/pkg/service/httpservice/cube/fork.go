// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

// Max concurrent derivations per fork request, capping the template-resolve
// DB fan-out that each derivation performs before entering the scheduler queue.
const forkCreateConcurrencyLimit = 8

// forkOverallTimeout bounds a whole fork request: snapshot budget plus a
// derive fan-out budget.
var forkOverallTimeout = templatecenter.SnapshotOperationTimeout() + 10*time.Minute

// Post-fork bookkeeping budgets, independent of an exhausted forkOverallTimeout.
const (
	forkSnapshotReclaimTimeout = 240 * time.Second
	forkRefRegisterTimeout     = 30 * time.Second
)

var (
	forkDealCubeboxCreateReqWithTemplateFn = dealCubeboxCreateReqWithTemplate
	forkCreateSandboxRunFn                 = sandbox.CreateSandbox
	resolveSourceAliasFn                   = resolveSourceSandboxAlias
)

func extendForkWriteDeadline(w http.ResponseWriter) {
	extendWriteDeadline(w, forkOverallTimeout+snapshotResponseWriteDeadlineBuffer)
}

// forkSandboxResult is the outcome of one requested fork.
type forkSandboxResult struct {
	Sandbox *types.CreateCubeSandboxRes `json:"sandbox,omitempty"`
	Ret     *types.Ret                  `json:"ret,omitempty"`
}

// forkSandboxResponse wraps the per-fork results.
type forkSandboxResponse struct {
	*types.Res
	Results []*forkSandboxResult `json:"results"`
}

// Only the server-side fork flow can supply these bindings. Each child
// receives its own copy before merging the ordinary snapshot policy.
type forkInputs struct {
	envVars     map[string]string
	credentials []*cubebox.AgentCredential
}

// forkSandboxFromSnapshot derives `count` sandboxes from one snapshot with
// bounded concurrency. Inputs are read-only across goroutines.
func forkSandboxFromSnapshot(
	ctx context.Context,
	requestID string,
	snapshotID string,
	count int,
	timeout *int,
	inputs forkInputs,
	alias string,
	mode snapshotmode.Mode,
) []*forkSandboxResult {
	results := make([]*forkSandboxResult, count)
	var wg sync.WaitGroup
	// Each derivation uses its own sub-ctx (avoids cross-goroutine replica
	// overwrite); each writes its own results index, so no lock is needed.
	// Per-slot requestIDs (parent-<idx>) keep logs/audit distinguishable.
	sem := make(chan struct{}, forkCreateConcurrencyLimit)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// A panic degrades to one error entry, not a process crash
			// (recover only works on the panicking goroutine).
			defer func() {
				if r := recover(); r != nil {
					CubeLog.WithContext(ctx).Errorf("fork derive %s-%d panic: %v", requestID, idx, r)
					results[idx] = &forkSandboxResult{Ret: forkRet(
						errorcode.ErrorCode_MasterInternalError,
						fmt.Sprintf("derive panic: %v", r),
					)}
				}
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			subCtx := withTemplateResolveResult(ctx, &templateResolveResult{})
			sb, ret := singleForkDerive(subCtx, fmt.Sprintf("%s-%d", requestID, idx), snapshotID, timeout, inputs, alias, mode)
			results[idx] = &forkSandboxResult{Sandbox: sb, Ret: ret}
		}(i)
	}
	wg.Wait()
	return results
}

// singleForkDerive derives one sandbox from `snapshotID`, returning its
// response or a business Ret on failure. `subCtx` carries its own templateResolveResult.
func singleForkDerive(
	subCtx context.Context,
	requestID string,
	snapshotID string,
	timeout *int,
	inputs forkInputs,
	alias string,
	mode snapshotmode.Mode,
) (*types.CreateCubeSandboxRes, *types.Ret) {
	req, err := buildForkCreateReq(requestID, snapshotID, timeout, inputs.envVars, alias, mode)
	if err != nil {
		return nil, forkRet(errorcode.ErrorCode_MasterParamsError, err.Error())
	}

	if len(inputs.credentials) > 0 {
		req.CubeNetworkConfig = &types.CubeNetworkConfig{Credentials: cubebox.CloneCredentials(inputs.credentials)}
	}
	if err := forkDealCubeboxCreateReqWithTemplateFn(subCtx, req); err != nil {
		return nil, forkRet(errorcode.ErrorCode(snapshotErrorCode(err)), err.Error())
	}
	// Mirror create: seed node affinity into the per-derivation ctx.
	subCtx, err = runInsReq2Affinity(subCtx, req)
	if err != nil {
		return nil, forkRet(errorcode.ErrorCode_MasterParamsError, err.Error())
	}
	if err := reserveCreatedSandboxRuntimeRef(subCtx, req); err != nil {
		return nil, forkRet(errorcode.ErrorCode(snapshotErrorCode(err)), err.Error())
	}
	ret := forkCreateSandboxRunFn(subCtx, req)
	releaseUndispatchedSnapshotCreate(subCtx, req, ret)
	if ret == nil {
		return nil, forkRet(errorcode.ErrorCode_MasterInternalError, "create returned nil")
	}
	if ret.Ret != nil && ret.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		return nil, ret.Ret
	}
	// Register the runtime ref (warn-and-keep on failure, as in createSandbox).
	// The budget is independent of the fork deadline so an edge-finishing
	// derivation still registers its ref.
	refCtx, refCancel := context.WithTimeout(context.WithoutCancel(subCtx), forkRefRegisterTimeout)
	defer refCancel()
	if err := registerForkRuntimeRef(refCtx, snapshotID, ret); err != nil {
		CubeLog.WithContext(refCtx).Warnf("register fork runtime ref failed: %v", err)
	}
	return ret, nil
}

// buildForkCreateReq builds a from-snapshot create request via
// constructCreateReq, replaying only the environment validated against
// the live source. The template merge must not reintroduce revoked values.
func buildForkCreateReq(
	requestID string,
	snapshotID string,
	timeout *int,
	envVars map[string]string,
	alias string,
	mode snapshotmode.Mode,
) (*types.CreateCubeSandboxReq, error) {
	// Mark as v2 snapshot create to route via template-center, matching
	// snapshot_ops.go's from-snapshot spawn (avoids the local-config path).
	annotations := map[string]string{
		constants.CubeAnnotationAppSnapshotTemplateID: snapshotID,
		constants.CubeAnnotationAppSnapshotVersion:    templatecenter.DefaultTemplateVersion,
	}
	// Inherit the source alias so fork reads match the fork response.
	if alias := strings.TrimSpace(alias); alias != "" {
		annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] = alias
	}
	payload := map[string]any{
		"requestID":   requestID,
		"annotations": annotations,
	}
	if len(envVars) > 0 {
		payload["create_time_env_vars"] = envVars
	}
	if timeout != nil {
		payload["timeout"] = *timeout
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(
		context.Background(), http.MethodPost, "http://fork.internal/fork", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(constants.Caller, "fork")
	req, err := constructCreateReq(httpReq)
	if err != nil {
		return nil, err
	}
	// Master-set from the record this fork just created.
	req.SnapshotMode = mode.String()
	return req, nil
}

// registerForkRuntimeRef registers a derived sandbox's runtime ref against the
// snapshot, preferring the replica the template-resolve phase already chose.
func registerForkRuntimeRef(ctx context.Context, snapshotID string, ret *types.CreateCubeSandboxRes) error {
	resolved := templateResolveResultFromContext(ctx)
	if resolved != nil && resolved.HasChosenReplica {
		return templatecenter.RegisterSnapshotRuntimeRefForCreatedSandboxWithReplica(
			ctx, snapshotID, ret.SandboxID, ret.HostID, ret.HostIP, resolved.ChosenReplica)
	}
	return templatecenter.RegisterSnapshotRuntimeRefForCreatedSandbox(
		ctx, snapshotID, ret.SandboxID, ret.HostID, ret.HostIP)
}

func forkRet(code errorcode.ErrorCode, msg string) *types.Ret {
	return &types.Ret{RetCode: int(code), RetMsg: msg}
}

// forkSandboxFromSourceRequest is the request body to fork a running sandbox
// into N copies: CubeMaster snapshots the source once, then derives N sandboxes
// from that snapshot.
type forkSandboxFromSourceRequest struct {
	RequestID       string  `json:"requestID,omitempty"`
	LegacyRequestID string  `json:"request_id,omitempty"`
	Count           int     `json:"count,omitempty"`
	Timeout         *int    `json:"timeout,omitempty"`
	Mode            *string `json:"mode,omitempty"`
}

func handleForkSandboxFromSandboxAction(c *gin.Context) {
	extendForkWriteDeadline(c.Writer)
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	req := &forkSandboxFromSourceRequest{}
	if err := common.GetBodyReq(c.Request, req); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		common.WriteAPI(c, &forkSandboxResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  err.Error(),
			}},
		})
		return
	}
	requestID := firstNonEmptyTrimmed(req.RequestID, req.LegacyRequestID)
	sandboxID := strings.TrimSpace(c.Param("sandbox_id"))
	if requestID == "" || sandboxID == "" {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		common.WriteAPI(c, &forkSandboxResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "request_id and sandbox_id are required",
			}},
		})
		return
	}
	mode := snapshotmode.Full
	if req.Mode != nil {
		parsed, err := snapshotmode.Parse(*req.Mode)
		if err != nil {
			rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
			common.WriteAPI(c, &forkSandboxResponse{
				Res: &types.Res{RequestID: requestID, Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  snapshotmode.ErrSnapshotModeInvalid + ": " + err.Error(),
				}},
			})
			return
		}
		mode = parsed
	}
	count := req.Count
	if count < 1 || count > 100 {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		common.WriteAPI(c, &forkSandboxResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "count must be between 1 and 100",
			}},
		})
		return
	}

	// The middleware always injects a trace; carry it into the detached ctx.
	ctx := CubeLog.WithRequestTrace(context.Background(), rt.DeepCopy())
	// Bound the whole fork; stalled derivations degrade to per-fork errors.
	ctx, cancel := context.WithTimeout(ctx, forkOverallTimeout)
	defer cancel()
	resp := &forkSandboxResponse{
		Res: &types.Res{
			RequestID: requestID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		},
	}
	if err := forkSandboxFromSource(ctx, requestID, sandboxID, count, req.Timeout, mode, resp); err != nil {
		code := snapshotErrorCode(err)
		resp.Res.Ret = &types.Ret{RetCode: int(code), RetMsg: err.Error()}
		resp.Results = nil
		rt.RetCode = int64(code)
		common.WriteAPI(c, resp)
		return
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	common.WriteAPI(c, resp)
}

// forkSandboxFromSource snapshots the source once, derives `count` sandboxes,
// and writes results into `resp`. The temp snapshot is reclaimed async.
func forkSandboxFromSource(
	ctx context.Context,
	requestID string,
	sandboxID string,
	count int,
	timeout *int,
	mode snapshotmode.Mode,
	resp *forkSandboxResponse,
) error {
	hostID, hostIP, err := resolveSnapshotHostFn(ctx, requestID, sandboxID)
	if err != nil {
		return err
	}
	alias := resolveSourceAliasFn(ctx, sandboxID)
	jobInfo, err := createSnapshotFn(ctx, requestID, sandboxID, hostID, hostIP, "", "", mode, 0)
	if err != nil {
		return err
	}
	snapshotID := strings.TrimSpace(jobInfo.TemplateID)
	if snapshotID == "" {
		return errors.New("snapshot create returned empty snapshot id")
	}

	inputs, inputErr := inheritedForkInputs(ctx, sandboxID, snapshotID)
	if inputErr == nil {
		resp.Results = forkSandboxFromSnapshot(ctx, requestID, snapshotID, count, timeout, inputs, alias, mode)
	}

	// Reclaim off the response path: a synchronous delete could push the
	// response past its write deadline.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				CubeLog.WithContext(ctx).Errorf("fork snapshot reclaim panic: %v", r)
			}
		}()
		// Fresh ctx/requestID: the create requestID trips DeleteSnapshot's guard.
		reclaimCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), forkSnapshotReclaimTimeout)
		defer cancel()
		if _, err := deleteSnapshotFn(reclaimCtx, requestID+"-reclaim", snapshotID, ""); err != nil {
			CubeLog.WithContext(reclaimCtx).Warnf("delete temp fork snapshot %s failed: %v", snapshotID, err)
		}
	}()
	return inputErr
}

// resolveSourceSandboxAlias returns the source sandbox's template alias from
// its persisted create spec; empty when absent or unreadable.
func resolveSourceSandboxAlias(ctx context.Context, sandboxID string) string {
	spec, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil || spec == nil {
		return ""
	}
	return strings.TrimSpace(spec.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias])
}

// Pair the snapshot environment with the live source's bindings. A snapshot
// may predate rotation/revocation, or be reconstructed from a base template.
// Never trust a saved template to grant credentials to a new sandbox.
func inheritedForkInputs(ctx context.Context, sandboxID, snapshotID string) (forkInputs, error) {
	tpl, err := templatecenter.GetTemplateRequest(ctx, snapshotID)
	if err != nil {
		return forkInputs{}, fmt.Errorf("read fork snapshot spec: %w", err)
	}
	if tpl == nil {
		return forkInputs{}, nil
	}
	if tpl.CredentialRevocationPending {
		return forkInputs{}, errors.New("source credential state unavailable for fork")
	}
	inputs := forkInputs{envVars: snapshotEnvironment(tpl, false)}
	if tpl.CubeNetworkConfig == nil || len(tpl.CubeNetworkConfig.Credentials) == 0 {
		return inputs, nil
	}
	source, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil || source == nil || source.CredentialRevocationPending {
		return forkInputs{}, errors.New("source credential state unavailable for fork")
	}
	if source.CubeNetworkConfig != nil {
		for _, c := range source.CubeNetworkConfig.Credentials {
			if c.GetPlaceholder() == "" || tpl.CreateTimeEnvVars[c.Name] != c.Placeholder {
				return forkInputs{}, errors.New("fork credential does not match snapshot environment")
			}
			inputs.envVars[c.Name] = c.Placeholder
			inputs.credentials = append(inputs.credentials, c)
		}
	}
	return inputs, nil
}
