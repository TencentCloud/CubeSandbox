package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	sandboxCreated = 0
	sandboxRunning = 1
	sandboxUnknown = 3
	sandboxPausing = 4
	sandboxPaused  = 5
	masterSuccess  = 200
	masterParams   = 130400
	masterConflict = 130409
)

type upgradeNode struct {
	IP                 string `json:"IP"`
	Healthy            bool   `json:"Healthy"`
	SchedulingDisabled bool   `json:"SchedulingDisabled"`
}

type nodeDeleteCheck struct {
	Isolated            bool   `json:"isolated"`
	CanDelete           bool   `json:"can_delete"`
	LiveSandboxes       int    `json:"live_sandboxes"`
	SandboxSpecs        int    `json:"sandbox_specs"`
	PauseSnapshots      int    `json:"pause_snapshots"`
	SnapshotRuntimeRefs int64  `json:"snapshot_runtime_refs"`
	UploadingSnapshots  int64  `json:"uploading_snapshots"`
	JFSStagingBlocks    uint64 `json:"jfs_staging_blocks"`
	LiveCheckSkipped    bool   `json:"live_check_skipped,omitempty"`
}

type upgradeSandbox struct {
	ID              string `json:"sandbox_id"`
	Status          int    `json:"status"`
	Backend         string `json:"backend"`
	PauseSnapshotID string `json:"pause_snapshot_id"`
	PauseStatus     string `json:"pause_status"`
	RemoteStatus    string `json:"remote_status"`
}

type upgradeAPI struct {
	client *http.Client
	ops    string
	master string
}

type apiStatus struct {
	code int
	json bool
}

func (status apiStatus) Error() string { return fmt.Sprintf("HTTP %d", status.code) }

// isAPINotFound reports a JSON 404 from CubeOps, distinguishing a missing
// node from a missing route (for example an older CubeOps during a rolling
// upgrade).
func isAPINotFound(err error) bool {
	var got apiStatus
	return errors.As(err, &got) && got.code == http.StatusNotFound && got.json
}

type masterStatus struct {
	Code    int    `json:"ret_code"`
	Message string `json:"ret_msg"`
	Reason  string `json:"ret_reason"`
}

func (status *masterStatus) Error() string {
	return fmt.Sprintf("CubeMaster returned %d: %s", status.Code, status.Message)
}

func (api upgradeAPI) request(ctx context.Context, method, endpoint string, payload, result any) error {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := api.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		return apiStatus{code: resp.StatusCode, json: strings.HasPrefix(contentType, "application/json")}
	}
	if result == nil {
		_, err := io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

func (api upgradeAPI) node(ctx context.Context, name string) (upgradeNode, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var state upgradeNode
	err := api.request(ctx, http.MethodGet, api.ops+"/internal/v1/nodes/"+url.PathEscape(name), nil, &state)
	return state, err
}

const (
	isolateDetailUpgrade = "cube-node-operator pause-resume upgrade"
	isolateDetailRetire  = "cube-node-operator node retire"
)

func (api upgradeAPI) isolate(ctx context.Context, name string, disabled bool, detail string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	method := http.MethodDelete
	var payload any
	if disabled {
		method = http.MethodPut
		payload = map[string]string{"detail": detail}
	}
	return api.request(ctx, method, api.ops+"/internal/v1/nodes/"+url.PathEscape(name)+"/isolation", payload, nil)
}

func (api upgradeAPI) deleteCheck(ctx context.Context, node string) (nodeDeleteCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var result nodeDeleteCheck
	err := api.request(ctx, http.MethodGet, api.ops+"/internal/v1/nodes/"+url.PathEscape(node)+"/delete-check", nil, &result)
	return result, err
}

func (api upgradeAPI) deleteNode(ctx context.Context, node string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := api.request(ctx, http.MethodDelete, api.ops+"/internal/v1/nodes/"+url.PathEscape(node), nil, nil)
	if isAPINotFound(err) {
		return nil
	}
	return err
}

func (api upgradeAPI) inventory(ctx context.Context, node string) ([]upgradeSandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var result struct {
		Ret  *masterStatus    `json:"ret"`
		Data []upgradeSandbox `json:"data"`
	}
	query := url.Values{"host_id": {node}}
	err := api.request(ctx, http.MethodGet, api.master+"/cube/sandbox/inventory?"+query.Encode(), nil, &result)
	if err != nil {
		return nil, err
	}
	if err := checkMaster(result.Ret); err != nil {
		return nil, err
	}
	if result.Data == nil {
		return nil, fmt.Errorf("CubeMaster returned no inventory data")
	}
	return result.Data, nil
}

func (api upgradeAPI) updateSandbox(ctx context.Context, action, id string) error {
	return api.sendSandboxUpdate(ctx, action, id, "")
}

func (api upgradeAPI) reconcilePause(ctx context.Context, id, expectedSnapshotID string) error {
	return api.sendSandboxUpdate(ctx, "pause", id, expectedSnapshotID)
}

func (api upgradeAPI) sendSandboxUpdate(ctx context.Context, action, id, expectedSnapshotID string) error {
	var result struct {
		Ret *masterStatus `json:"ret"`
	}
	request := map[string]string{"requestID": rand.Text(), "sandbox_id": id, "action": action}
	if expectedSnapshotID != "" {
		request["expected_pause_snapshot_id"] = expectedSnapshotID
	}
	if err := api.request(ctx, http.MethodPost, api.master+"/cube/sandbox/update", request, &result); err != nil {
		return err
	}
	return checkMaster(result.Ret)
}

func isAPIStatus(err error, status int) bool {
	var got apiStatus
	return errors.As(err, &got) && got.code == status
}

func checkMaster(status *masterStatus) error {
	if status == nil {
		return fmt.Errorf("CubeMaster response has no ret status")
	}
	if status.Code != masterSuccess {
		return status
	}
	return nil
}

func resumeConverged(err error) bool {
	if err == nil {
		return true
	}
	var status *masterStatus
	if !errors.As(err, &status) {
		return false
	}
	return status.Message == "sandbox not found" || strings.HasSuffix(status.Message, " is already running")
}

func resumeSnapshotUnavailable(err error) bool {
	var status *masterStatus
	return errors.As(err, &status) && status.Code == masterParams && status.Reason == "resume_unrecoverable"
}
