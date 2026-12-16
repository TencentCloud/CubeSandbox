// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubemaster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// CMError carries a CubeMaster business error (non-zero ret_code) out of
// readResponse so that handlers can map it to the correct HTTP status code
// instead of collapsing every business error into 502. See R11.
type CMError struct {
	RetCode int
	RetMsg  string
}

func (e *CMError) Error() string {
	return fmt.Sprintf("cubemaster error %d: %s", e.RetCode, e.RetMsg)
}

// HTTPError carries a CubeMaster failure that arrived as an HTTP status rather
// than as a ret_code in a 200 body. Both shapes occur, and a caller that knows
// only about CMError mis-handles this one silently: errors.As(&CMError) fails,
// so the response arrives as an opaque error and collapses into a generic 502
// regardless of what it said. Keeping it typed lets a caller ask the same
// question of either shape.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("cubemaster returned %d: %s", e.Status, e.Body)
}

// IsNotFound reports a not-found that CubeMaster stated in its response
// envelope, whatever status carried it — the status and the ret_code are chosen
// independently on that side (meta's writeErr derives 130404 from
// gorm.ErrRecordNotFound while the status comes from the call site), so keying
// on one channel alone would make the answer depend on which one was used.
//
// A bare 404 with a body that is not one of CubeMaster's envelopes deliberately
// does NOT count. CubeMaster states resource-not-found in the envelope; it does
// not answer a missing resource with a bare HTTP 404. So an opaque 404 is
// evidence about the *route* — a wrong base URL, a proxy in the path, gin's own
// "404 page not found" — and treating it as a missing resource sends the caller
// after the wrong fix while the real problem is that we never reached
// CubeMaster at all.
//
// The same reasoning bounds the other end, and that boundary is deliberate: a
// 5xx never counts, even when it carries a 130404 envelope — the one
// combination of status and ret_code the paragraph above does not cover. Such a
// response reaches callers as the opaque failure it always was, CubeMaster's
// text included.
func (e *HTTPError) IsNotFound() bool {
	// A 5xx is the server saying it failed, not that the thing is missing. Even
	// when such a body carries a not-found envelope, the caller cannot fix it by
	// supplying something different, so classifying it as not-found turns a
	// transient server failure into client-correctable advice.
	if e.Status >= http.StatusInternalServerError {
		return false
	}
	cmErr := CMError{RetCode: retCodeFromBody([]byte(e.Body))}
	return cmErr.IsNotFound()
}

// retCodeFromBody extracts CubeMaster's business ret_code from a response body,
// returning 0 when the body is not one of its envelopes.
func retCodeFromBody(data []byte) int {
	var envelope struct {
		Ret struct {
			RetCode int `json:"ret_code"`
		} `json:"ret"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return 0
	}
	return envelope.Ret.RetCode
}

// IsNotFound returns true for CubeMaster "not found" ret codes.
func (e *CMError) IsNotFound() bool {
	return e.RetCode == 130404 || e.RetCode == 404
}

// IsConflict returns true for CubeMaster "conflict" ret codes.
func (e *CMError) IsConflict() bool {
	return e.RetCode == 130409 || e.RetCode == 409
}

// IsPausing returns true for the "sandbox is pausing; retry later" ret code.
// Used by DELETE /sandboxes/:id to return 503 + Retry-After.
func (e *CMError) IsPausing() bool {
	return e.RetCode == 130490
}

// IsResumeFailed returns true for "failed to resume paused sandbox before delete".
// Used by DELETE /sandboxes/:id to return 503 + Retry-After.
func (e *CMError) IsResumeFailed() bool {
	return e.RetCode == 130589
}

// IsResumeRollbackPending reports cleanup of a previous failed resume.
func (e *CMError) IsResumeRollbackPending() bool {
	return e.RetCode == 130600
}

// IsCapacity returns true for "resume rejected by capacity policy".
// Used by DELETE /sandboxes/:id to return 409 Conflict.
func (e *CMError) IsCapacity() bool {
	return e.RetCode == 130409
}

// RetryAfter returns the Retry-After value (seconds) for retryable errors,
// or 0 if the error is not retryable.
func (e *CMError) RetryAfter() int {
	switch {
	case e.IsPausing(), e.IsResumeRollbackPending():
		return 2
	case e.IsResumeFailed():
		return 5
	default:
		return 0
	}
}

// Client is a thin HTTP client wrapping CubeMaster REST API.
type Client struct {
	baseURL string
	http    *http.Client
}

// New creates a CubeMaster client pointing at baseURL.
//
// The HTTP client does NOT set a global Timeout — that would break long
// operations like snapshot create/rollback (R12). Instead, per-request
// deadlines are controlled by the context passed by each caller. The
// transport keeps idle connection pooling for efficiency.
func New(baseURL string) *Client {
	return &Client{
		baseURL: trimTrailingSlash(baseURL),
		http: &http.Client{
			Transport: &http.Transport{
				MaxIdleConnsPerHost: 100,
			},
		},
	}
}

// GetSandbox fetches sandbox detail from CubeMaster.
//
// sandboxID and instanceType are passed via query parameters using net/url
// to ensure they are properly percent-encoded. Hand-rolled fmt.Sprintf
// concatenation is unsafe — values containing '&', '=', or '#' could let a
// caller inject extra query parameters or break out of the query string
// entirely. See SECURITY.md for the original advisory.
func (c *Client) GetSandbox(ctx context.Context, sandboxID, instanceType string) (json.RawMessage, error) {
	return c.getWithQuery(ctx, "/cube/sandbox/info", map[string]string{
		"sandbox_id":    sandboxID,
		"instance_type": instanceType,
	})
}

// ListSandboxes fetches the sandbox list from CubeMaster.
func (c *Client) ListSandboxes(ctx context.Context) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/list", map[string]interface{}{
		"start_idx": 1,
		"size":      500,
	})
}

// CreateSandbox creates a sandbox via CubeMaster.
func (c *Client) CreateSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox", body)
}

// DeleteSandbox deletes a sandbox via CubeMaster.
func (c *Client) DeleteSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.deleteWithBody(ctx, "/cube/sandbox", body)
}

// CreateSnapshot creates a snapshot via CubeMaster.
func (c *Client) CreateSnapshot(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/snapshot", body)
}

// GetSnapshot fetches a single snapshot via CubeMaster.
func (c *Client) GetSnapshot(ctx context.Context, snapshotID string) (json.RawMessage, error) {
	return c.get(ctx, "/cube/snapshot/"+url.PathEscape(snapshotID))
}

// GetTemplate fetches template info from CubeMaster.
func (c *Client) GetTemplate(ctx context.Context, templateID string) (json.RawMessage, error) {
	return c.get(ctx, "/cube/template/"+url.PathEscape(templateID))
}

// DeleteSnapshot deletes a snapshot via CubeMaster.
func (c *Client) DeleteSnapshot(ctx context.Context, snapshotID string) (json.RawMessage, error) {
	return c.deleteWithBody(ctx, "/cube/snapshot/"+url.PathEscape(snapshotID), map[string]interface{}{})
}

// RollbackSandbox rolls back a sandbox to a snapshot via CubeMaster.
func (c *Client) RollbackSandbox(ctx context.Context, sandboxID string, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/"+url.PathEscape(sandboxID)+"/rollback", body)
}

// UpdateSandbox sends a pause/resume action to CubeMaster.
func (c *Client) UpdateSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/update", body)
}

// ConnectSandbox resumes a paused sandbox via CubeMaster (POST /cube/sandbox/connect).
func (c *Client) ConnectSandbox(ctx context.Context, sandboxID string, timeout int) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/connect", map[string]interface{}{
		"sandbox_id":    sandboxID,
		"instance_type": "cubebox",
		"timeout":       timeout,
	})
}

// --- SDK-facing methods (direct CubeMaster REST calls) ---

// ListSandboxesWithBody lists sandboxes with a custom request body.
func (c *Client) ListSandboxesWithBody(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/list", body)
}

// SetSandboxTimeout sets an absolute TTL for a sandbox.
func (c *Client) SetSandboxTimeout(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/timeout", body)
}

// RefreshSandbox extends a sandbox's TTL by a delta.
func (c *Client) RefreshSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/refresh", body)
}

// GetSandboxLogs fetches sandbox stdout/stderr logs.
func (c *Client) GetSandboxLogs(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/logs", body)
}

// ConnectSandboxWithBody resumes a paused sandbox with a custom request body.
func (c *Client) ConnectSandboxWithBody(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/sandbox/connect", body)
}

// ListSnapshots lists snapshots with query parameters.
func (c *Client) ListSnapshots(ctx context.Context, params map[string]string) (json.RawMessage, error) {
	return c.getWithQuery(ctx, "/cube/snapshot", params)
}

// ListTemplates lists templates, or fetches a single one when templateID is non-empty.
func (c *Client) ListTemplates(ctx context.Context, templateID string, includeRequest bool) (json.RawMessage, error) {
	params := map[string]string{}
	if templateID != "" {
		params["template_id"] = templateID
	}
	if includeRequest {
		params["include_request"] = "true"
	}
	return c.getWithQuery(ctx, "/cube/template", params)
}

// CreateTemplateFromImage creates a template from an OCI image.
func (c *Client) CreateTemplateFromImage(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/template/from-image", body)
}

// RedoTemplate rebuilds an existing template.
func (c *Client) RedoTemplate(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/template/redo", body)
}

// DeleteTemplate deletes a template by id.
func (c *Client) DeleteTemplate(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.deleteWithBody(ctx, "/cube/template", body)
}

// GetTemplateBuildStatus fetches the build status for a template build job.
func (c *Client) GetTemplateBuildStatus(ctx context.Context, buildID string) (json.RawMessage, error) {
	return c.get(ctx, "/cube/template/build/"+url.PathEscape(buildID)+"/status")
}

// StartTemplateBuild starts (or retries) a template build job.
func (c *Client) StartTemplateBuild(ctx context.Context, buildID string, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/template/build/"+url.PathEscape(buildID), body)
}

// GetTemplateCompat fetches the template compatibility matrix.
func (c *Client) GetTemplateCompat(ctx context.Context) (json.RawMessage, error) {
	return c.get(ctx, "/cube/template/compat")
}

// AdoptTemplateCompatBaseline adopts the compatibility baseline for a template.
func (c *Client) AdoptTemplateCompatBaseline(ctx context.Context, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/cube/template/compat", body)
}

// RequestIDFromContext returns the inbound trace RequestID, or a fresh UUID
// when none is set. Outbound bodies reuse it for cross-service correlation.
func RequestIDFromContext(ctx context.Context) string {
	if rt := cubelog.GetTraceInfo(ctx); rt != nil && rt.RequestID != "" {
		return rt.RequestID
	}
	return uuid.NewString()
}

// EnsureRequestID writes requestID/RequestID/request_id into body, returns the
// id used. All three spellings are written because CubeMaster binds a different
// one per endpoint; unknown keys are ignored on decode. Non-map bodies —
// including a typed-nil map, which escapes the `body == nil` check and would
// panic on assignment — are a no-op.
func EnsureRequestID(ctx context.Context, body interface{}) string {
	rid := RequestIDFromContext(ctx)
	if body == nil || rid == "" {
		return rid
	}
	m, ok := body.(map[string]interface{})
	if !ok || m == nil {
		return rid
	}
	m["requestID"] = rid
	m["RequestID"] = rid
	m["request_id"] = rid
	return rid
}

// EnsureRequestIDQuery injects the inbound trace RequestID into query params
// and returns the id that was used (see EnsureRequestID).
//
// Both `requestID` and `request_id` are written because CubeMaster binds a
// different one per endpoint; PascalCase `RequestID` is not read from query.
func EnsureRequestIDQuery(ctx context.Context, params map[string]string) string {
	rid := RequestIDFromContext(ctx)
	if params != nil {
		params["requestID"] = rid
		params["request_id"] = rid
	}
	return rid
}

// --- internal helpers ---

func (c *Client) get(ctx context.Context, path string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	rid := RequestIDFromContext(ctx)
	setTraceHeaders(req, rid)
	// Inject RequestID into query params for cross-service trace correlation.
	q := req.URL.Query()
	q.Set("requestID", rid)
	q.Set("request_id", rid)
	req.URL.RawQuery = q.Encode()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readResponse(resp)
}

func (c *Client) getWithQuery(ctx context.Context, path string, params map[string]string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	rid := EnsureRequestIDQuery(ctx, params)
	q := req.URL.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	req.URL.RawQuery = q.Encode()
	setTraceHeaders(req, rid)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readResponse(resp)
}

func (c *Client) post(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	rid := EnsureRequestID(ctx, body)
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	setTraceHeaders(req, rid)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readResponse(resp)
}

func (c *Client) delete(ctx context.Context, path string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	setTraceHeaders(req, RequestIDFromContext(ctx))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readResponse(resp)
}

func (c *Client) deleteWithBody(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	rid := EnsureRequestID(ctx, body)
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	setTraceHeaders(req, rid)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readResponse(resp)
}

func readResponse(resp *http.Response) (json.RawMessage, error) {
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		// Typed; the message is byte-identical to the previous fmt.Errorf so
		// logs and any operator greps keep working.
		return nil, &HTTPError{Status: resp.StatusCode, Body: string(data)}
	}
	// Check CubeMaster business error code. CubeMaster uses ret_code=200 for
	// success (and sometimes 0). Any other value is a failure, even when HTTP
	// status is 200. Return a typed CMError so handlers can map ret_code to
	// the correct HTTP status (404/409/503) instead of collapsing to 502.
	var envelope struct {
		Ret struct {
			RetCode int    `json:"ret_code"`
			RetMsg  string `json:"ret_msg"`
		} `json:"ret"`
	}
	if json.Unmarshal(data, &envelope) == nil && envelope.Ret.RetCode != 0 && envelope.Ret.RetCode != 200 {
		return nil, &CMError{RetCode: envelope.Ret.RetCode, RetMsg: envelope.Ret.RetMsg}
	}
	return json.RawMessage(data), nil
}

func trimTrailingSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

func setTraceHeaders(req *http.Request, rid string) {
	// CubeOps is the caller here; the inbound client identity stays in our stat
	// log. CubeMaster uses X-Caller for logging, sandbox caller label and gRPC
	// pool keying only — not authn/authz or quotas.
	req.Header.Set("X-Caller", "cubeops")
	// rid is passed in, not re-derived from req.Context(), so the header matches
	// the body/query id.
	if rid != "" {
		req.Header.Set("X-RequestID", rid)
	}
}

// CountNodeSandboxes returns how many sandboxes CubeMaster reports on hostID.
// Uses /cube/sandbox/inventory which surfaces cubelet list failures as a
// non-success ret_code (fail-closed) — see service.ErrSandboxCheckFailed.
func (c *Client) CountNodeSandboxes(ctx context.Context, hostID string) (int, error) {
	if hostID == "" {
		return 0, errors.New("CountNodeSandboxes: host_id is required")
	}
	raw, err := c.getWithQuery(ctx, "/cube/sandbox/inventory", map[string]string{
		"host_id":   hostID,
		"start_idx": "1",
		"size":      "1",
	})
	if err != nil {
		return 0, err
	}
	var env struct {
		Ret struct {
			RetCode int    `json:"ret_code"`
			RetMsg  string `json:"ret_msg"`
		} `json:"ret"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, fmt.Errorf("count node sandboxes: unmarshal envelope: %w", err)
	}
	if env.Ret.RetCode != 0 && env.Ret.RetCode != 200 {
		return 0, &CMError{RetCode: env.Ret.RetCode, RetMsg: env.Ret.RetMsg}
	}
	trimmed := bytes.TrimSpace(env.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, errors.New("count node sandboxes: data missing or null (cubelet may be unreachable)")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(env.Data, &items); err != nil {
		return 0, fmt.Errorf("count node sandboxes: unexpected data shape: %s", string(env.Data))
	}
	return len(items), nil
}

// EvacuateNode rebuilds a lost node's restartable sandboxes elsewhere.
func (c *Client) EvacuateNode(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/evacuate", body)
}

// DestroyNodeSandboxes destroys sandboxes on a lost node without calling it.
func (c *Client) DestroyNodeSandboxes(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error) {
	return c.post(ctx, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/sandboxes/destroy", body)
}

// NodeDeleteCheckResult is CubeMaster's node deletion admission check.
type NodeDeleteCheckResult struct {
	NodeID              string `json:"node_id"`
	CanDelete           bool   `json:"can_delete"`
	LiveSandboxes       int    `json:"live_sandboxes"`
	SandboxSpecs        int    `json:"sandbox_specs"`
	PauseSnapshots      int    `json:"pause_snapshots"`
	SnapshotRuntimeRefs int64  `json:"snapshot_runtime_refs"`
}

// NodeCleanupResult summarizes CubeMaster's post-delete metadata cleanup.
type NodeCleanupResult struct {
	NodeID                    string `json:"node_id"`
	ReplicasDeleted           int64  `json:"replicas_deleted"`
	TemplatesRefreshed        int    `json:"templates_refreshed"`
	PlacementsDeleted         int64  `json:"placements_deleted"`
	JobsFailed                int64  `json:"jobs_failed"`
	LocalSnapshotsFailed      int64  `json:"local_snapshots_failed"`
	ForceSandboxesDestroyed   int    `json:"force_sandboxes_destroyed"`
	ForcePauseBindingsDeleted int    `json:"force_pause_bindings_deleted"`
}

// CheckNodeDelete asks CubeMaster whether a node is free of sandbox state.
func (c *Client) CheckNodeDelete(ctx context.Context, nodeID string, checkLive bool) (*NodeDeleteCheckResult, error) {
	if nodeID == "" {
		return nil, errors.New("CheckNodeDelete: nodeID is required")
	}
	raw, err := c.getWithQuery(ctx, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/delete-check", map[string]string{
		"check_live": strconv.FormatBool(checkLive),
	})
	if err != nil {
		return nil, err
	}
	var out NodeDeleteCheckResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("check node delete: decode response: %w", err)
	}
	return &out, nil
}

// CleanupDeletedNode asks CubeMaster to remove metadata tied to nodeID.
func (c *Client) CleanupDeletedNode(ctx context.Context, nodeID, hostIP string, force bool) (*NodeCleanupResult, error) {
	if nodeID == "" {
		return nil, errors.New("CleanupDeletedNode: nodeID is required")
	}
	raw, err := c.post(ctx, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/cleanup", map[string]any{
		"host_ip": hostIP,
		"force":   force,
	})
	if err != nil {
		return nil, err
	}
	var out NodeCleanupResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("cleanup deleted node: decode response: %w", err)
	}
	return &out, nil
}
