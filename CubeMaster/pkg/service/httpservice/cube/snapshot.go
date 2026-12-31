// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

var (
	createSnapshotFn       = templatecenter.SubmitSandboxSnapshotWithTTL
	getSnapshotInfoFn      = templatecenter.GetSnapshotInfo
	listSnapshotsFn        = templatecenter.ListSnapshots
	listSnapshotStorageFn  = templatecenter.ListSnapshotStorageStatus
	deleteSnapshotFn       = templatecenter.DeleteSnapshot
	rollbackSnapshotFn     = templatecenter.RollbackSandboxToSnapshot
	getSnapshotOperationFn = templatecenter.GetSnapshotOperation
	resolveSnapshotHostFn  = resolveSandboxHost
	restoreCompatFn        = templatecenter.EvaluateSnapshotRestoreCompat

	listCompatibleNodesForSnapshotFn = templatecenter.ListCompatibleNodesForSnapshot
	listCompatibleNodesForFactorsFn  = templatecenter.ListCompatibleNodesForFactors
)

const snapshotResponseWriteDeadlineBuffer = 30 * time.Second

// snapshotCreateRequest is the public HTTP body for "snapshot a running
// sandbox". After the Phase 4 hard break the caller only supplies identifiers
// and the optional display name; the canonical create-time spec is loaded
// internally from sandboxspec (Phase 1).
type snapshotCreateRequest struct {
	RequestID       string  `json:"request_id,omitempty"`
	LegacyRequestID string  `json:"requestID,omitempty"`
	SandboxID       string  `json:"sandbox_id,omitempty"`
	DisplayName     string  `json:"display_name,omitempty"`
	Backend         string  `json:"backend,omitempty"`
	Mode            *string `json:"mode,omitempty"`
	TTLSeconds      int64   `json:"ttl_seconds,omitempty"`
}

type snapshotRollbackRequest struct {
	RequestID       string `json:"request_id,omitempty"`
	LegacyRequestID string `json:"requestID,omitempty"`
	SandboxID       string `json:"sandbox_id,omitempty"`
	SnapshotID      string `json:"snapshot_id,omitempty"`
	InstanceType    string `json:"instance_type,omitempty"`
	Backend         string `json:"backend,omitempty"`
}

type snapshotDeleteRequest struct {
	RequestID       string `json:"request_id,omitempty"`
	LegacyRequestID string `json:"requestID,omitempty"`
	InstanceType    string `json:"instance_type,omitempty"`
	Backend         string `json:"backend,omitempty"`
}

type snapshotResponse struct {
	*types.Res
	Snapshot  *snapshotResource  `json:"snapshot,omitempty"`
	Operation *operationResource `json:"operation,omitempty"`
}

type snapshotListResponse struct {
	*types.Res
	Data      []*snapshotResource `json:"data,omitempty"`
	NextToken string              `json:"next_token,omitempty"`
}

type snapshotStorageResponse struct {
	*types.Res
	Data []*snapshotStorageResource `json:"data,omitempty"`
}

type operationResponse struct {
	*types.Res
	Operation *operationResource `json:"operation,omitempty"`
}

type restoreCompatResponse struct {
	*types.Res
	Compatible bool                                    `json:"compatible"`
	SnapshotID string                                  `json:"snapshot_id,omitempty"`
	OriginNode string                                  `json:"origin_node,omitempty"`
	TargetNode string                                  `json:"target_node,omitempty"`
	Reason     string                                  `json:"reason,omitempty"`
	Dimensions []templatecenter.RestoreCompatDimension `json:"dimensions,omitempty"`
}

type compatibleNodesResponse struct {
	*types.Res
	SnapshotID string                          `json:"snapshot_id,omitempty"`
	OriginNode string                          `json:"origin_node,omitempty"`
	Reason     string                          `json:"reason,omitempty"`
	Warning    string                          `json:"warning,omitempty"`
	Nodes      []templatecenter.CompatibleNode `json:"nodes"`
}

type snapshotResource struct {
	SnapshotID                string                         `json:"snapshot_id,omitempty"`
	InstanceType              string                         `json:"instance_type,omitempty"`
	Version                   string                         `json:"version,omitempty"`
	Status                    string                         `json:"status,omitempty"`
	DisplayName               string                         `json:"display_name,omitempty"`
	OriginSandboxID           string                         `json:"origin_sandbox_id,omitempty"`
	OriginNodeID              string                         `json:"origin_node_id,omitempty"`
	OriginNodeIP              string                         `json:"origin_node_ip,omitempty"`
	OriginMachineType         string                         `json:"origin_machine_type,omitempty"`
	StorageBackend            string                         `json:"storage_backend,omitempty"`
	Backend                   string                         `json:"backend,omitempty"`
	Mode                      string                         `json:"mode,omitempty"`
	RemoteStatus              string                         `json:"remote_status,omitempty"`
	RootfsSizeBytesAtSnapshot uint64                         `json:"rootfs_size_bytes_at_snapshot,omitempty"`
	LastError                 string                         `json:"last_error,omitempty"`
	CreatedAt                 string                         `json:"created_at,omitempty"`
	ExpiresAt                 string                         `json:"expires_at,omitempty"`
	RuntimeRefCount           int64                          `json:"runtime_ref_count,omitempty"`
	RuntimeRefSandboxes       []string                       `json:"runtime_ref_sandboxes,omitempty"`
	Replicas                  []templatecenter.ReplicaStatus `json:"replicas,omitempty"`
	CreateRequest             *types.CreateCubeSandboxReq    `json:"create_request,omitempty"`
}

type operationResource struct {
	OperationID  string `json:"operation_id,omitempty"`
	SnapshotID   string `json:"snapshot_id,omitempty"`
	SandboxID    string `json:"sandbox_id,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
	Operation    string `json:"operation,omitempty"`
	Status       string `json:"status,omitempty"`
	Phase        string `json:"phase,omitempty"`
	Progress     int32  `json:"progress,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	AttemptNo    int32  `json:"attempt_no,omitempty"`
	RetryOfJobID string `json:"retry_of_job_id,omitempty"`
	ResourceType string `json:"resource_type,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
}

type snapshotStorageResource struct {
	NodeID        string `json:"node_id,omitempty"`
	NodeIP        string `json:"node_ip,omitempty"`
	UsagePct      uint64 `json:"usage_pct,omitempty"`
	Mode          string `json:"mode,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	LastUpdatedAt int64  `json:"last_updated_at,omitempty"`
}

func createSnapshotGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	extendSnapshotWriteDeadline(c.Writer)
	resp := createSnapshot(c.Request, rt)
	// Snapshot create returns HTTP 200 on business failures, so flag the real ret_code.
	if sr, ok := resp.(*snapshotResponse); ok && sr.Res != nil && sr.Res.Ret != nil {
		telemetry.RecordRetCode(c.Request.Context(), sr.Res.Ret.RetCode)
	}
	common.WriteAPI(c, resp)
}

func getSnapshotGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, getSnapshot(c.Request, rt, c.Param("snapshot_id")))
}

func restoreCompatGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, restoreCompat(c.Request, rt, c.Param("snapshot_id")))
}

// restoreCompat fronts GET /cube/snapshot/{snapshot_id}/restore-compat?target_node=B
// and judges whether the snapshot (created on its origin node A) can be restored
// on target node B, requiring strict equality of CPU feature set and host
// kernel + KVM ABI.
func restoreCompat(r *http.Request, rt *CubeLog.RequestTrace, snapshotID string) interface{} {
	requestID := requestIDFromQuery(r)
	targetNode := strings.TrimSpace(r.URL.Query().Get("target_node"))
	if strings.TrimSpace(snapshotID) == "" || targetNode == "" {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &restoreCompatResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "snapshot_id and target_node are required",
			}},
		}
	}
	result, err := restoreCompatFn(r.Context(), snapshotID, targetNode)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		return &restoreCompatResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: code, RetMsg: err.Error()}},
		}
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	return &restoreCompatResponse{
		Res:        &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"}},
		Compatible: result.Compatible,
		SnapshotID: result.SnapshotID,
		OriginNode: result.OriginNode,
		TargetNode: result.TargetNode,
		Reason:     result.Reason,
		Dimensions: result.Dimensions,
	}
}

func compatibleNodesGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, compatibleNodes(c.Request, rt, c.Param("snapshot_id")))
}

func compatibleNodesByFactorsGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, compatibleNodesByFactors(c.Request, rt))
}

// compatibleNodesByFactors fronts GET /cube/snapshot/compatible-nodes-by-factors
// — the snapshot-less form of the compatible-nodes lookup. The caller supplies
// the required host facts (cpuid_hash + host_kernel_release) directly, so there
// is no snapshot_id segment to pass. See compatibleNodes for the shared
// by-factor judgment.
func compatibleNodesByFactors(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	requestID := requestIDFromQuery(r)
	query := r.URL.Query()
	includeAll := strings.EqualFold(query.Get("include_all"), "true") || query.Get("include_all") == "1"
	cpuidHash := strings.TrimSpace(query.Get("cpuid_hash"))
	kernelRelease := strings.TrimSpace(query.Get("host_kernel_release"))
	result, resp := listCompatibleNodesByFactors(r, rt, requestID, cpuidHash, kernelRelease, includeAll)
	if resp != nil {
		return resp
	}
	return compatibleNodesSuccess(rt, requestID, result)
}

// listCompatibleNodesByFactors runs the bare-factor judgment shared by both the
// dedicated route and the legacy query-param mode on /compatible-nodes. It
// returns either a result or a ready-to-send error response (exactly one is
// non-nil). Both required dimensions must be supplied together: with only one,
// the missing required dimension fails closed against every candidate and the
// caller gets a silently-empty list, so the under-specified query is rejected.
func listCompatibleNodesByFactors(r *http.Request, rt *CubeLog.RequestTrace, requestID, cpuidHash, kernelRelease string, includeAll bool) (*templatecenter.CompatibleNodesResult, *compatibleNodesResponse) {
	if cpuidHash == "" || kernelRelease == "" {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return nil, &compatibleNodesResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "bare-factor mode requires both cpuid_hash and host_kernel_release",
			}},
		}
	}
	factors := &nodemeta.HostFacts{
		CPUIDHash:         cpuidHash,
		HostKernelRelease: kernelRelease,
	}
	result, err := listCompatibleNodesForFactorsFn(r.Context(), factors, includeAll)
	if err != nil {
		return nil, compatibleNodesErrorResponse(rt, requestID, err)
	}
	return result, nil
}

// compatibleNodesErrorResponse maps a listing error to a response.
func compatibleNodesErrorResponse(rt *CubeLog.RequestTrace, requestID string, err error) *compatibleNodesResponse {
	code := snapshotErrorCode(err)
	if errors.Is(err, templatecenter.ErrRestoreCompatNoFactors) {
		code = int(errorcode.ErrorCode_MasterParamsError)
	}
	rt.RetCode = int64(code)
	return &compatibleNodesResponse{
		Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: code, RetMsg: err.Error()}},
	}
}

// compatibleNodesSuccess builds the success response from a result.
func compatibleNodesSuccess(rt *CubeLog.RequestTrace, requestID string, result *templatecenter.CompatibleNodesResult) *compatibleNodesResponse {
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	return &compatibleNodesResponse{
		Res:        &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"}},
		SnapshotID: result.SnapshotID,
		OriginNode: result.OriginNode,
		Reason:     result.Reason,
		Warning:    result.Warning,
		Nodes:      result.Nodes,
	}
}

// compatibleNodes fronts GET /cube/snapshot/{snapshot_id}/compatible-nodes and
// returns every healthy node whose required host facts match, in a single call.
// Two modes share the route: by-snapshot (default) uses the snapshot's frozen
// origin facts; bare-factor (when cpuid_hash query is present) judges against
// caller-supplied facts for snapshot-less diagnosis. The bare-factor mode is
// also served without a dummy snapshot_id segment by the dedicated
// /compatible-nodes-by-factors route (compatibleNodesByFactors). ?include_all=true
// returns every evaluated node with its dimensions instead of only the matching ones.
func compatibleNodes(r *http.Request, rt *CubeLog.RequestTrace, snapshotID string) interface{} {
	requestID := requestIDFromQuery(r)
	query := r.URL.Query()
	includeAll := strings.EqualFold(query.Get("include_all"), "true") || query.Get("include_all") == "1"

	cpuidHash := strings.TrimSpace(query.Get("cpuid_hash"))
	kernelRelease := strings.TrimSpace(query.Get("host_kernel_release"))
	if cpuidHash != "" || kernelRelease != "" {
		result, resp := listCompatibleNodesByFactors(r, rt, requestID, cpuidHash, kernelRelease, includeAll)
		if resp != nil {
			return resp
		}
		return compatibleNodesSuccess(rt, requestID, result)
	}

	if strings.TrimSpace(snapshotID) == "" {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &compatibleNodesResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "snapshot_id or cpuid_hash is required",
			}},
		}
	}
	result, err := listCompatibleNodesForSnapshotFn(r.Context(), snapshotID, includeAll)
	if err != nil {
		return compatibleNodesErrorResponse(rt, requestID, err)
	}
	return compatibleNodesSuccess(rt, requestID, result)
}

func deleteSnapshotGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	extendSnapshotWriteDeadline(c.Writer)
	common.WriteAPI(c, deleteSnapshot(c.Request, rt, c.Param("snapshot_id")))
}

// capabilitiesResponse is the snapshot modes this Master build accepts on
// create and fork; per-sandbox eligibility is reported per request through the
// stable error identifiers.
type capabilitiesResponse struct {
	*types.Res
	SnapshotModes []string `json:"snapshot_modes"`
}

func handleCapabilitiesAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	response := &capabilitiesResponse{
		Res: &types.Res{
			RequestID: requestIDFromQuery(c.Request),
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		},
		SnapshotModes: []string{string(snapshotmode.Full), string(snapshotmode.FsOnly)},
	}
	rt.RequestID = response.Res.RequestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	common.WriteAPI(c, response)
}

func handleSnapshotStorageAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	refreshParam := strings.TrimSpace(c.Query("refresh"))
	refresh := strings.EqualFold(refreshParam, "true") || refreshParam == "1"
	data, err := listSnapshotStorageFn(c.Request.Context(), refresh)
	response := &snapshotStorageResponse{
		Res: &types.Res{
			RequestID: requestIDFromQuery(c.Request),
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		},
		Data: make([]*snapshotStorageResource, 0, len(data)),
	}
	for i := range data {
		response.Data = append(response.Data, snapshotStorageResourceFromStatus(data[i]))
	}
	if err != nil {
		response.Res.Ret.RetMsg = err.Error()
	}
	rt.RequestID = response.Res.RequestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	common.WriteAPI(c, response)
}

func handleSandboxRollbackAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	extendSnapshotWriteDeadline(c.Writer)
	retCode := int(errorcode.ErrorCode_MasterParamsError)
	defer func() {
		telemetry.RecordRetCode(c.Request.Context(), retCode)
	}()
	req := &snapshotRollbackRequest{}
	if err := common.GetBodyReq(c.Request, req); err != nil {
		common.WriteAPI(c, &operationResponse{
			Res: &types.Res{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_MasterParamsError), RetMsg: err.Error()}},
		})
		return
	}
	requestID := firstNonEmptyTrimmed(req.RequestID, req.LegacyRequestID)
	if requestID != "" {
		telemetry.SetAttrs(c.Request.Context(), telemetry.Str(telemetry.AttrRequestID, requestID))
	}
	pathSandboxID := c.Param("sandbox_id")
	if req.SandboxID == "" {
		req.SandboxID = pathSandboxID
	}
	if requestID == "" || strings.TrimSpace(req.SandboxID) == "" || strings.TrimSpace(req.SnapshotID) == "" {
		common.WriteAPI(c, &operationResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "request_id, sandbox_id and snapshot_id are required",
			}},
		})
		return
	}
	// Resolve short/full IDs before comparing path vs body so a short prefix
	// and the matching full ID are not treated as a mismatch.
	if resolved, ret := sandbox.NormalizeSandboxIDParam(c.Request.Context(), req.SandboxID); ret != nil {
		retCode = ret.RetCode
		common.WriteAPI(c, &operationResponse{Res: &types.Res{Ret: ret}})
		return
	} else {
		req.SandboxID = resolved
	}
	if pathSandboxID != "" {
		resolvedPath, pathRet := sandbox.NormalizeSandboxIDParam(c.Request.Context(), pathSandboxID)
		if pathRet != nil {
			retCode = pathRet.RetCode
			common.WriteAPI(c, &operationResponse{Res: &types.Res{Ret: pathRet}})
			return
		}
		if resolvedPath != req.SandboxID {
			common.WriteAPI(c, &operationResponse{
				Res: &types.Res{Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  "sandbox_id in path does not match request body",
				}},
			})
			return
		}
	}
	telemetry.SetAttrs(c.Request.Context(),
		telemetry.Str(telemetry.AttrSandboxID, req.SandboxID),
		telemetry.Str(telemetry.AttrSnapshotID, strings.TrimSpace(req.SnapshotID)),
	)
	ctx, cancel := snapshotExecutionContext(c.Request.Context(), map[string]any{
		"RequestId":  requestID,
		"Action":     "RollbackSnapshot",
		"SnapshotID": req.SnapshotID,
		"SandboxID":  req.SandboxID,
	})
	defer cancel()
	info, err := rollbackSnapshotFn(ctx, requestID, req.SandboxID, req.SnapshotID, req.InstanceType, req.Backend)
	if err != nil {
		code := snapshotErrorCode(err)
		retCode = code
		rt.RetCode = int64(code)
		common.WriteAPI(c, &operationResponse{
			Res: &types.Res{
				RequestID: requestID,
				Ret:       &types.Ret{RetCode: code, RetMsg: err.Error()},
			},
		})
		return
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	retCode = int(errorcode.ErrorCode_Success)
	telemetry.SetAttrs(c.Request.Context(), telemetry.Str(telemetry.AttrJobID, info.JobID))
	common.WriteAPI(c, &operationResponse{
		Res: &types.Res{
			RequestID: requestID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		},
		Operation: operationResourceFromInfo(snapshotOperationInfoFromJob(info)),
	})
}

func extendSnapshotWriteDeadline(w http.ResponseWriter) {
	extendWriteDeadline(w, templatecenter.SnapshotOperationTimeout()+snapshotResponseWriteDeadlineBuffer)
}

func extendWriteDeadline(w http.ResponseWriter, budget time.Duration) {
	deadline := time.Now().Add(budget)
	if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		log.G(context.Background()).Warnf("set response write deadline failed: %v", err)
	}
}

func snapshotExecutionContext(parent context.Context, fields map[string]any) (context.Context, context.CancelFunc) {
	base := context.Background()
	if rt := CubeLog.GetTraceInfo(parent); rt != nil {
		base = CubeLog.WithRequestTrace(base, rt.DeepCopy())
	}
	base = telemetry.DetachTrace(base, parent)
	return context.WithTimeout(log.WithLogger(base, log.G(parent).WithFields(fields)), templatecenter.SnapshotOperationTimeout())
}

func handleSnapshotOperationAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	operationID := c.Param("operation_id")
	requestID := requestIDFromQuery(c.Request)
	if operationID == "" {
		common.WriteAPI(c, &operationResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "operation_id is required",
			}},
		})
		return
	}
	info, err := getSnapshotOperationFn(c.Request.Context(), operationID)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		common.WriteAPI(c, &operationResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: code, RetMsg: err.Error()}},
		})
		return
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	common.WriteAPI(c, &operationResponse{
		Res:       &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"}},
		Operation: operationResourceFromInfo(info),
	})
}

func createSnapshot(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	req := &snapshotCreateRequest{}
	if err := common.GetBodyReq(r, req); err != nil {
		return &snapshotResponse{
			Res: &types.Res{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_MasterParamsError), RetMsg: err.Error()}},
		}
	}
	requestID := firstNonEmptyTrimmed(req.RequestID, req.LegacyRequestID)
	if requestID != "" {
		telemetry.SetAttrs(r.Context(), telemetry.Str(telemetry.AttrRequestID, requestID))
	}
	sandboxID := strings.TrimSpace(req.SandboxID)
	if sandboxID == "" {
		return &snapshotResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "sandbox_id is required",
			}},
		}
	}
	if req.TTLSeconds < 0 {
		return &snapshotResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "ttl_seconds must be greater than or equal to zero",
			}},
		}
	}
	telemetry.SetAttrs(r.Context(), telemetry.Str(telemetry.AttrSandboxID, sandboxID))
	if resolved, ret := sandbox.NormalizeSandboxIDParam(r.Context(), req.SandboxID); ret != nil {
		return &snapshotResponse{Res: &types.Res{Ret: ret}}
	} else {
		req.SandboxID = resolved
		telemetry.SetAttrs(r.Context(), telemetry.Str(telemetry.AttrSandboxID, resolved))
	}
	mode := snapshotmode.Full
	if req.Mode != nil {
		parsed, err := snapshotmode.Parse(*req.Mode)
		if err != nil {
			return &snapshotResponse{
				Res: &types.Res{Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  snapshotmode.ErrSnapshotModeInvalid + ": " + err.Error(),
				}},
			}
		}
		mode = parsed
	}
	if requestID == "" {
		return &snapshotResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "request_id is required",
			}},
		}
	}
	ctx, cancel := snapshotExecutionContext(r.Context(), map[string]any{
		"RequestId": requestID,
		"Action":    "CreateSnapshot",
		"SandboxID": req.SandboxID,
	})
	defer cancel()
	hostID, hostIP, err := resolveSnapshotHostFn(ctx, requestID, req.SandboxID)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		return &snapshotResponse{
			Res: &types.Res{
				RequestID: requestID,
				Ret:       &types.Ret{RetCode: code, RetMsg: err.Error()},
			},
		}
	}
	ctx = log.WithLogger(ctx, log.G(ctx).WithFields(map[string]any{
		"RequestId":   requestID,
		"SandboxHost": hostIP,
	}))
	info, err := createSnapshotFn(ctx, requestID, req.SandboxID, hostID, hostIP, req.DisplayName, req.Backend, mode, req.TTLSeconds)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		return &snapshotResponse{
			Res: &types.Res{
				RequestID: requestID,
				Ret:       &types.Ret{RetCode: code, RetMsg: err.Error()},
			},
		}
	}
	snapshotInfo, err := getSnapshotInfoFn(ctx, info.TemplateID, false)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		return &snapshotResponse{
			Res: &types.Res{
				RequestID: requestID,
				Ret:       &types.Ret{RetCode: code, RetMsg: err.Error()},
			},
		}
	}
	snapshot, err := snapshotResourceFromInfo(snapshotInfo)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &snapshotResponse{
			Res: &types.Res{
				RequestID: requestID,
				Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_MasterInternalError), RetMsg: "failed to sanitize response"},
			},
		}
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	telemetry.SetAttrs(r.Context(),
		telemetry.Str(telemetry.AttrSnapshotID, info.TemplateID),
		telemetry.Str(telemetry.AttrJobID, info.JobID),
	)
	return &snapshotResponse{
		Res: &types.Res{
			RequestID: requestID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		},
		Snapshot:  snapshot,
		Operation: operationResourceFromInfo(snapshotOperationInfoFromJob(info)),
	}
}

func getSnapshot(r *http.Request, rt *CubeLog.RequestTrace, snapshotID string) interface{} {
	requestID := requestIDFromQuery(r)
	if snapshotID == "" {
		infos, nextToken, err := listSnapshotsFn(r.Context(), &templatecenter.ListSnapshotsOptions{
			SnapshotID: strings.TrimSpace(r.URL.Query().Get("snapshot_id")),
			SandboxID:  strings.TrimSpace(r.URL.Query().Get("sandbox_id")),
			Name:       strings.TrimSpace(r.URL.Query().Get("name")),
			Status:     strings.TrimSpace(r.URL.Query().Get("status")),
			Backend:    strings.TrimSpace(r.URL.Query().Get("backend")),
			Limit:      parsePositiveIntQuery(r, "limit"),
			NextToken:  strings.TrimSpace(r.URL.Query().Get("next_token")),
		})
		if err != nil {
			code := snapshotErrorCode(err)
			rt.RetCode = int64(code)
			return &snapshotListResponse{
				Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: code, RetMsg: err.Error()}},
			}
		}
		rsp := &snapshotListResponse{
			Res:       &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"}},
			Data:      make([]*snapshotResource, 0, len(infos)),
			NextToken: nextToken,
		}
		for i := range infos {
			item := infos[i]
			resource, err := snapshotResourceFromInfo(&item)
			if err != nil {
				rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
				return &snapshotListResponse{
					Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_MasterInternalError), RetMsg: "failed to sanitize response"}},
				}
			}
			rsp.Data = append(rsp.Data, resource)
		}
		rt.RequestID = requestID
		rt.RetCode = int64(errorcode.ErrorCode_Success)
		return rsp
	}
	includeRequest := r.URL.Query().Get("include_request") == "true" || r.URL.Query().Get("include_request") == "1"
	info, err := getSnapshotInfoFn(r.Context(), snapshotID, includeRequest)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		return &snapshotResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: code, RetMsg: err.Error()}},
		}
	}
	snapshot, err := snapshotResourceFromInfo(info)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &snapshotResponse{
			Res: &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_MasterInternalError), RetMsg: "failed to sanitize response"}},
		}
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	return &snapshotResponse{
		Res:      &types.Res{RequestID: requestID, Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"}},
		Snapshot: snapshot,
	}
}

// deleteSnapshot fronts `DELETE /cube/snapshot/{snapshot_id}`.
//
// Success means the snapshot is logically retired: List/Get hide it and it
// can no longer create or roll back. With no runtime refs, physical cleanup
// is also synchronous (15 min cap); otherwise the row is tombstoned and
// bytes are reclaimed later. CREATING / DELETING / active job → conflict;
// no polling path.
func deleteSnapshot(r *http.Request, rt *CubeLog.RequestTrace, snapshotID string) interface{} {
	if snapshotID == "" {
		return &operationResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "snapshot_id is required",
			}},
		}
	}
	deleteReq := &snapshotDeleteRequest{}
	if r.ContentLength > 0 {
		if err := common.GetBodyReq(r, deleteReq); err != nil {
			return &operationResponse{
				Res: &types.Res{Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  err.Error(),
				}},
			}
		}
	}
	requestID := firstNonEmptyTrimmed(deleteReq.RequestID, deleteReq.LegacyRequestID, requestIDFromQuery(r))
	if requestID == "" {
		return &operationResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "request_id is required",
			}},
		}
	}
	instanceType := firstNonEmptyTrimmed(deleteReq.InstanceType, r.URL.Query().Get("instance_type"))
	ctx, cancel := snapshotExecutionContext(r.Context(), map[string]any{
		"RequestId":  requestID,
		"Action":     "DeleteSnapshot",
		"SnapshotID": snapshotID,
	})
	defer cancel()
	info, err := deleteSnapshotFn(ctx, requestID, snapshotID, instanceType)
	if err != nil {
		code := snapshotErrorCode(err)
		rt.RetCode = int64(code)
		return &operationResponse{
			Res: &types.Res{
				RequestID: requestID,
				Ret:       &types.Ret{RetCode: code, RetMsg: err.Error()},
			},
		}
	}
	rt.RequestID = requestID
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	return &operationResponse{
		Res: &types.Res{
			RequestID: requestID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		},
		Operation: operationResourceFromInfo(snapshotOperationInfoFromJob(info)),
	}
}

// errSandboxNotFound signals that a source sandbox does not exist. snapshotErrorCode
// maps it to NotFound so fork / create-snapshot return 404 instead of 400.
var errSandboxNotFound = errors.New("sandbox not found")

func resolveSandboxHost(ctx context.Context, requestID, sandboxID string) (string, string, error) {
	hostID, hostIP, _ := sandbox.SandboxHost(ctx, sandboxID)
	if hostIP == "" {
		infoRsp := sandbox.SandboxInfo(ctx, &types.GetCubeSandboxReq{
			RequestID: requestID,
			SandboxID: sandboxID,
		})
		if infoRsp == nil || infoRsp.Ret == nil || infoRsp.Ret.RetCode != int(errorcode.ErrorCode_Success) || len(infoRsp.Data) == 0 {
			if infoRsp != nil && infoRsp.Ret != nil && infoRsp.Ret.RetCode == int(errorcode.ErrorCode_NotFound) {
				return "", "", fmt.Errorf("%w: %s", errSandboxNotFound, sandboxID)
			}
			msg := "sandbox not found"
			if infoRsp != nil && infoRsp.Ret != nil && infoRsp.Ret.RetMsg != "" {
				msg = infoRsp.Ret.RetMsg
			}
			return "", "", errors.New(msg)
		}
		hostIP = infoRsp.Data[0].HostIP
		hostID = infoRsp.Data[0].HostID
	}
	if hostID == "" && hostIP != "" {
		if n, ok := localcache.GetNodesByIp(hostIP); ok && n != nil {
			hostID = n.ID()
		}
	}
	if hostIP == "" || hostID == "" {
		return "", "", errors.New("unable to resolve sandbox host")
	}
	return hostID, hostIP, nil
}

func snapshotErrorCode(err error) int {
	if err == nil {
		return int(errorcode.ErrorCode_Success)
	}
	switch {
	case isSnapshotConflictError(err):
		return int(errorcode.ErrorCode_Conflict)
	case errors.Is(err, templatecenter.ErrSnapshotNotFound),
		errors.Is(err, templatecenter.ErrSnapshotOperationNotFound),
		errors.Is(err, templatecenter.ErrTemplateNotFound),
		errors.Is(err, errSandboxNotFound):
		return int(errorcode.ErrorCode_NotFound)
	case errors.Is(err, templatecenter.ErrTemplateStoreNotInitialized):
		return int(errorcode.ErrorCode_DBError)
	case isMySQLLockError(err):
		return int(errorcode.ErrorCode_DBError)
	case errors.Is(err, sandboxlock.ErrLockNotAcquired):
		return int(errorcode.ErrorCode_Conflict)
	case errors.Is(err, sandboxlock.ErrRedisUnavailable):
		return int(errorcode.ErrorCode_MasterUnavailable)
	case errors.Is(err, context.DeadlineExceeded):
		return int(errorcode.ErrorCode_MasterInternalError)
	}
	// A stable identifier outranks the default: it survives the trip from
	// Cubelet through the job's error_message, where it sits inside a longer
	// sentence and is therefore matched by containment. This runs after the
	// sentinel checks so an id that merely looks like an identifier (not-found
	// messages quote the requested id) keeps its own status.
	switch snapshotmode.Classify(err.Error()) {
	case snapshotmode.KindClientError:
		return int(errorcode.ErrorCode_MasterParamsError)
	case snapshotmode.KindPrecondition:
		return int(errorcode.ErrorCode_Conflict)
	case snapshotmode.KindUnavailable:
		return int(errorcode.ErrorCode_MasterUnavailable)
	}
	return int(errorcode.ErrorCode_MasterParamsError)
}

func isMySQLLockError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case 1205, 1213:
			return true
		}
	}
	message := err.Error()
	return strings.Contains(message, "Error 1213") ||
		strings.Contains(message, "Error 1205") ||
		strings.Contains(message, "Deadlock found when trying to get lock") ||
		strings.Contains(message, "Lock wait timeout exceeded")
}

func snapshotOperationInfoFromJob(info *types.TemplateImageJobInfo) *templatecenter.SnapshotOperationInfo {
	if info == nil {
		return nil
	}
	return &templatecenter.SnapshotOperationInfo{
		OperationID:  info.JobID,
		SnapshotID:   info.ResourceID,
		SandboxID:    info.SandboxID,
		RequestID:    info.RequestID,
		Operation:    info.Operation,
		Status:       info.Status,
		Phase:        info.Phase,
		Progress:     info.Progress,
		ErrorMessage: info.ErrorMessage,
		AttemptNo:    info.AttemptNo,
		RetryOfJobID: info.RetryOfJobID,
		ResourceType: info.ResourceType,
		ResourceID:   info.ResourceID,
	}
}

func snapshotResourceFromInfo(info *templatecenter.SnapshotInfo) (*snapshotResource, error) {
	if info == nil {
		return nil, nil
	}
	createReq, err := sanitizeTemplateCreateRequest(info.CreateRequest)
	if err != nil {
		return nil, err
	}
	return &snapshotResource{
		SnapshotID:                info.SnapshotID,
		InstanceType:              info.InstanceType,
		Version:                   info.Version,
		Status:                    info.Status,
		DisplayName:               info.DisplayName,
		OriginSandboxID:           info.OriginSandboxID,
		OriginNodeID:              info.OriginNodeID,
		OriginNodeIP:              info.OriginNodeIP,
		OriginMachineType:         info.OriginMachineType,
		StorageBackend:            firstNonEmptyTrimmed(info.Backend, info.StorageBackend),
		Backend:                   firstNonEmptyTrimmed(info.Backend, info.StorageBackend),
		Mode:                      info.Mode,
		RemoteStatus:              info.RemoteStatus,
		RootfsSizeBytesAtSnapshot: info.RootfsSizeBytesAtSnapshot,
		LastError:                 info.LastError,
		CreatedAt:                 info.CreatedAt,
		ExpiresAt:                 info.ExpiresAt,
		RuntimeRefCount:           info.RuntimeRefCount,
		RuntimeRefSandboxes:       append([]string(nil), info.RuntimeRefSandboxes...),
		Replicas:                  append([]templatecenter.ReplicaStatus(nil), info.Replicas...),
		CreateRequest:             createReq,
	}, nil
}

func operationResourceFromInfo(info *templatecenter.SnapshotOperationInfo) *operationResource {
	if info == nil {
		return nil
	}
	return &operationResource{
		OperationID:  info.OperationID,
		SnapshotID:   info.SnapshotID,
		SandboxID:    info.SandboxID,
		RequestID:    info.RequestID,
		Operation:    info.Operation,
		Status:       info.Status,
		Phase:        info.Phase,
		Progress:     info.Progress,
		ErrorMessage: info.ErrorMessage,
		AttemptNo:    info.AttemptNo,
		RetryOfJobID: info.RetryOfJobID,
		ResourceType: info.ResourceType,
		ResourceID:   info.ResourceID,
	}
}

func snapshotStorageResourceFromStatus(info templatecenter.SnapshotStorageStatus) *snapshotStorageResource {
	return &snapshotStorageResource{
		NodeID:        info.NodeID,
		NodeIP:        info.NodeIP,
		UsagePct:      info.UsagePct,
		Mode:          info.Mode,
		LastError:     info.LastError,
		LastUpdatedAt: info.LastUpdatedAt,
	}
}

func requestIDFromQuery(r *http.Request) string {
	if r == nil {
		return ""
	}
	return firstNonEmptyTrimmed(r.URL.Query().Get("request_id"), r.URL.Query().Get("requestID"))
}

func requestIDFromNestedRequest(req *types.Request) string {
	if req == nil {
		return ""
	}
	return strings.TrimSpace(req.RequestID)
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parsePositiveIntQuery(r *http.Request, key string) int {
	if r == nil {
		return 0
	}
	value := strings.TrimSpace(r.URL.Query().Get(key))
	if value == "" {
		return 0
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0
	}
	return parsed
}

func isSnapshotConflictError(err error) bool {
	switch {
	case errors.Is(err, templatecenter.ErrTemplateAttemptInProgress),
		errors.Is(err, templatecenter.ErrSnapshotExpired),
		errors.Is(err, templatecenter.ErrFilesystemOnlySharedVolume),
		errors.Is(err, templatecenter.ErrTemplateInUse),
		errors.Is(err, templatecenter.ErrTemplateHasNoReadyReplica),
		errors.Is(err, templatecenter.ErrSnapshotReplicaMetadataIncomplete),
		errors.Is(err, templatecenter.ErrDuplicateTemplate):
		return true
	default:
		return false
	}
}
