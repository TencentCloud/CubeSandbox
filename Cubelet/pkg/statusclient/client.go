// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package statusclient posts sandbox restart status to CubeMaster.
// A failed post never affects the restart itself. The JSON names match
// CubeMaster's /internal/v1/sandbox-status:batch handler.
package statusclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
)

// ErrIdleResponseRead indicates a failed or oversized body, even if the status was received.
var ErrIdleResponseRead = errors.New("could not read bounded idle response")

const idleCandidatePath = "/internal/v1/idle/candidates"

const reportPath = "/internal/v1/sandbox-status:batch"

// Item is one sandbox's restart status.
type Item struct {
	SandboxID               string            `json:"sandbox_id"`
	HostID                  string            `json:"host_id"`
	Phase                   string            `json:"phase"`
	RestartPolicy           string            `json:"restart_policy"`
	RestartState            string            `json:"restart_state"`
	RestartCount            int32             `json:"restart_count"`
	LastExitCode            *int32            `json:"last_exit_code,omitempty"`
	LastExitReason          string            `json:"last_exit_reason,omitempty"`
	LastRestartAt           *time.Time        `json:"last_restart_at,omitempty"`
	LastSuccessfulRestartAt *time.Time        `json:"last_successful_restart_at,omitempty"`
	LastFailedRestartAt     *time.Time        `json:"last_failed_restart_at,omitempty"`
	NextRestartAt           *time.Time        `json:"next_restart_at,omitempty"`
	StatusSeq               int64             `json:"status_seq"`
	SandboxIP               string            `json:"sandbox_ip,omitempty"`
	ContainerToHostPorts    map[string]string `json:"container_to_host_ports,omitempty"`
}

type batchRequest struct {
	HostID string `json:"host_id"`
	Items  []Item `json:"items"`
}

// Client posts batches to CubeMaster. Cubelet and CubeMaster sit on the
// internal network, which sandboxes cannot reach, so the request carries no token.
type Client struct {
	base string
	http *http.Client
}

// NewFromConfig builds a client from the node config.
func NewFromConfig() *Client {
	return &Client{
		base: masterBase(),
		http: &http.Client{Timeout: 5 * time.Second},
	}
}

func masterBase() string {
	addr := ""
	if c := config.GetConfig(); c != nil {
		addr = strings.TrimSpace(c.MetaServerConfig.CubeMasterHTTPAddr)
	}
	if addr == "" {
		addr = "127.0.0.1:8089"
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	return strings.TrimRight(addr, "/")
}

// IdlePolicy is the node-local timeout window for a sandbox. Cubelet only
// observes idleness and does not interpret Master's on_timeout action.
type IdlePolicy struct {
	SandboxID      string `json:"sandbox_id"`
	PolicyID       string `json:"policy_id"`
	TimeoutSeconds *int64 `json:"timeout_seconds"`
	PolicyAgeMs    *int64 `json:"policy_age_ms,omitempty"`
}

type IdleCandidate struct {
	SandboxID string `json:"sandbox_id"`
	NodeID    string `json:"node_id"`
	PolicyID  string `json:"policy_id"`
	Exited    bool   `json:"exited,omitempty"`
}

// IdleReportResult describes Master's response to ReportIdle. On 409 Conflict,
// Policy may carry the latest committed revision so Cubelet can re-arm its
// timer without an extra round trip.
type IdleReportResult struct {
	StatusCode int
	Policy     *IdlePolicy
}

func (c *Client) doIdlePost(ctx context.Context, path string, timeout time.Duration, input any, bodyLimit int64) (int, []byte, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if path == idleCandidatePath {
		telemetry.InjectHTTP(ctx, req.Header)
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if timeout > 0 {
		client.Timeout = timeout
	}
	rsp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(rsp.Body, 4096))
		_ = rsp.Body.Close()
	}()
	if bodyLimit <= 0 {
		return rsp.StatusCode, nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(rsp.Body, bodyLimit+1))
	if err != nil || int64(len(b)) > bodyLimit {
		return rsp.StatusCode, nil, ErrIdleResponseRead
	}
	return rsp.StatusCode, b, nil
}

func (c *Client) IdlePolicies(ctx context.Context, node string, ids []string) ([]IdlePolicy, []string, error) {
	status, b, err := c.doIdlePost(ctx, "/internal/v1/idle/policies", 15*time.Second, struct {
		NodeID string   `json:"node_id"`
		IDs    []string `json:"sandbox_ids"`
	}{node, ids}, 1<<20)
	if err != nil {
		return nil, nil, err
	}
	if status < 200 || status >= 300 {
		return nil, nil, fmt.Errorf("idle endpoint /internal/v1/idle/policies: http %d", status)
	}
	var rsp struct {
		Policies []IdlePolicy `json:"policies"`
		RetryIDs []string     `json:"retry_ids"`
	}
	if err := json.Unmarshal(b, &rsp); err != nil {
		return nil, nil, err
	}
	return rsp.Policies, rsp.RetryIDs, nil
}

func (c *Client) ReportIdle(ctx context.Context, candidate IdleCandidate) (IdleReportResult, error) {
	// Reporting can synchronously wait for Master to complete a CoW pause.
	status, b, err := c.doIdlePost(ctx, idleCandidatePath, 150*time.Second, candidate, 4096)
	res := IdleReportResult{StatusCode: status}
	if err != nil {
		return res, err
	}
	if status >= 200 && status < 300 {
		return res, nil
	}
	if status == http.StatusConflict && len(b) > 0 {
		var p IdlePolicy
		if json.Unmarshal(b, &p) == nil && p.PolicyID != "" && p.TimeoutSeconds != nil {
			res.Policy = &p
		}
	}
	return res, fmt.Errorf("idle endpoint /internal/v1/idle/candidates: http %d", status)
}

// Report posts items. An empty batch is a no-op.
func (c *Client) Report(ctx context.Context, hostID string, items []Item) error {
	if c == nil {
		return errors.New("nil status client")
	}
	if len(items) == 0 {
		return nil
	}
	body, err := json.Marshal(batchRequest{HostID: hostID, Items: items})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+reportPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	rsp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer rsp.Body.Close()
	if rsp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, rsp.Body)
		return nil
	}
	slurp, _ := io.ReadAll(io.LimitReader(rsp.Body, 512))
	return fmt.Errorf("sandbox status report: http %d: %s", rsp.StatusCode, strings.TrimSpace(string(slurp)))
}
