// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package sandswap is a minimal client for the Sandswap gateway's agent API
// (POST /agent/execute, /agent/exec/status, /agent/exec/kill, /agent/file) and
// the human API used by the benchmark harness (agent + SandFS CRUD).
//
// Wire shapes follow docs/reference/agent-api.md and human-api.md in the
// Sandswap repository.
package sandswap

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
)

// Client talks to one Sandswap gateway. Connections are kept alive so a
// sequence of commands from one agent can land inside the gateway's sticky
// lease window (the warm path).
type Client struct {
	Agent string // base URL of the agent listener, e.g. http://127.0.0.1:3000
	Human string // base URL of the human listener, e.g. http://127.0.0.1:3100
	HC    *http.Client
}

func New(agent, human string) *Client {
	return &Client{
		Agent: strings.TrimRight(agent, "/"),
		Human: strings.TrimRight(human, "/"),
		HC: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 64,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// APIError is a structured error returned by the gateway.
type APIError struct {
	Status       int    `json:"-"`
	Code         string `json:"error_code"`
	Message      string `json:"error"`
	Retryable    bool   `json:"retryable"`
	RetryAfterMS int    `json:"retry_after_ms"`
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s (http %d, code %s)", e.Message, e.Status, e.Code)
	}
	return fmt.Sprintf("%s (http %d)", e.Message, e.Status)
}

// IsRetryable reports whether the gateway labelled the error retryable
// (SANDBOX_CLEANING, NO_AVAILABLE_SANDBOX, SANDFS_NOT_ACTIVE, ...).
func (e *APIError) IsRetryable() bool { return e.Retryable }

// Retry codes the gateway documents as transient.
const (
	CodeSandboxCleaning    = "SANDBOX_CLEANING"
	CodeNoAvailableSandbox = "NO_AVAILABLE_SANDBOX"
	CodeSandfsNotActive    = "SANDFS_NOT_ACTIVE"
)

func parseAPIError(status int, body []byte) *APIError {
	e := &APIError{Status: status}
	if len(body) > 0 {
		_ = json.Unmarshal(body, e)
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
	}
	if e.Message == "" {
		e.Message = http.StatusText(status)
	}
	return e
}

func (c *Client) doJSON(ctx context.Context, method, url, apiKey string, in, out any) error {
	var body io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := c.HC.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return parseAPIError(resp.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// ExecuteRequest mirrors the gateway's ExecuteRequest body.
type ExecuteRequest struct {
	SandfsID string `json:"sandfs_id"`
	// Exactly one of Code and Argv is set. Argv executes the vector directly
	// (no shell); Code is a shell program run through /bin/sh -c.
	Code            string            `json:"code,omitempty"`
	Argv            []string          `json:"argv,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	Cwd             string            `json:"cwd,omitempty"`
	Language        string            `json:"language,omitempty"`
	Timeout         int               `json:"timeout,omitempty"` // seconds; 0 = gateway default
	Background      bool              `json:"background,omitempty"`
	LeaseDuration   int               `json:"lease_duration,omitempty"` // background only
	InstallPackages bool              `json:"install_packages,omitempty"`
}

// ExecuteResponse mirrors the gateway's ExecuteResponse body.
type ExecuteResponse struct {
	Stdout            string `json:"stdout"`
	Stderr            string `json:"stderr"`
	StdoutTruncated   bool   `json:"stdout_truncated"`
	StderrTruncated   bool   `json:"stderr_truncated"`
	ExitCode          int    `json:"exit_code"`
	ExecID            string `json:"exec_id"`
	Status            string `json:"status"` // done | running | killed | timed_out | expired | not_found
	ExecDurationNS    uint64 `json:"exec_duration_ns"`
	SandlotDurationNS uint64 `json:"sandlot_duration_ns"`
	GatewayDurationNS uint64 `json:"gateway_duration_ns"`
	Error             string `json:"error"`
}

// ExecStatusResponse is the body of /agent/exec/status.
type ExecStatusResponse struct {
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func (c *Client) Execute(ctx context.Context, apiKey string, req ExecuteRequest) (*ExecuteResponse, error) {
	if req.Code != "" && req.Language == "" {
		req.Language = "shell"
	}
	var out ExecuteResponse
	if err := c.doJSON(ctx, http.MethodPost, c.Agent+"/agent/execute", apiKey, &req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ExecStatus(ctx context.Context, apiKey, sandfsID, execID string) (*ExecStatusResponse, error) {
	var out ExecStatusResponse
	err := c.doJSON(ctx, http.MethodPost, c.Agent+"/agent/exec/status", apiKey,
		map[string]string{"sandfs_id": sandfsID, "exec_id": execID}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ExecKill(ctx context.Context, apiKey, sandfsID, execID string) error {
	return c.doJSON(ctx, http.MethodPost, c.Agent+"/agent/exec/kill", apiKey,
		map[string]string{"sandfs_id": sandfsID, "exec_id": execID}, nil)
}

// FileRequest mirrors the gateway's FileRequest body. Paths are relative to
// the SandFS workspace.
type FileRequest struct {
	SandfsID   string `json:"sandfs_id"`
	Action     string `json:"action"` // read|write|stat|list_dir|mkdir|remove|rename
	Path       string `json:"path"`
	NewPath    string `json:"new_path,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
	Length     int64  `json:"length,omitempty"`
	Mode       uint32 `json:"mode,omitempty"`
	Recursive  bool   `json:"recursive,omitempty"`
	Depth      uint32 `json:"depth,omitempty"`
	Data       string `json:"data,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
}

// FileResponse is the body of /agent/file. Which fields are set depends on
// the action; stat returns the entry fields at the top level.
type FileResponse struct {
	OK         bool            `json:"ok"`
	Data       string          `json:"data"`
	DataBase64 string          `json:"data_base64"`
	IsText     bool            `json:"is_text"`
	Size       int64           `json:"size"`
	EntriesRaw json.RawMessage `json:"entries"`

	// stat: the warden's entry JSON is returned unwrapped.
	Entry *Entry `json:"-"`
}

// Entry is the warden's EntryInfo shape shared by stat and list_dir.
type Entry struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	FileType     string `json:"file_type"` // file | dir | symlink | truncated
	Size         uint64 `json:"size"`
	Mode         uint32 `json:"mode"`
	ModifiedTime string `json:"modified_time"`
}

// Entries decodes a list_dir response.
func (r *FileResponse) Entries() ([]Entry, error) {
	if len(r.EntriesRaw) == 0 {
		return nil, nil
	}
	var out []Entry
	if err := json.Unmarshal(r.EntriesRaw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ErrNotFound is returned for a warden "path does not exist" app error.
var ErrNotFound = errors.New("path does not exist")

// isNoSuchPath recognises the warden's ENOENT wordings across its ops
// ("path does not exist", "No such file or directory", "not found").
func isNoSuchPath(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "does not exist") ||
		strings.Contains(m, "no such file") ||
		strings.Contains(m, "not found")
}

// File performs one file operation. App-level errors (HTTP 400 with a warden
// message) are returned as *APIError; a missing path maps to ErrNotFound.
func (c *Client) File(ctx context.Context, apiKey string, req FileRequest) (*FileResponse, error) {
	buf, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Agent+"/agent/file", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := c.HC.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 80<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		apiErr := parseAPIError(resp.StatusCode, raw)
		if isNoSuchPath(apiErr.Message) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, apiErr.Message)
		}
		return nil, apiErr
	}
	out := &FileResponse{}
	if req.Action == "stat" {
		out.Entry = &Entry{}
		if err := json.Unmarshal(raw, out.Entry); err != nil {
			return nil, fmt.Errorf("stat response: %w", err)
		}
		return out, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("file response: %w", err)
	}
	return out, nil
}

// --- human API (used by the harness and the smoke test only) ---

// HumanCreateAgent is the body of POST /human/agent.
type HumanCreateAgent struct {
	Name string `json:"name"`
}

// HumanAgent is the response of POST /human/agent.
type HumanAgent struct {
	AgentID string `json:"agent_id"`
	APIKey  string `json:"api_key"`
}

// HumanCreateSandfs is the body of POST /human/sandfs.
type HumanCreateSandfs struct {
	AgentID  string `json:"agent_id"`
	Name     string `json:"name"`
	Template string `json:"template"`
	Mode     string `json:"mode"`
	VCPUs    uint32 `json:"vcpus,omitempty"`
	MemoryMB uint64 `json:"memory_mb,omitempty"`
}

// HumanSandfs is the response of POST /human/sandfs.
type HumanSandfs struct {
	SandfsID   string `json:"sandfs_id"`
	AgentID    string `json:"agent_id"`
	RootfsPath string `json:"rootfs_path"`
	Template   string `json:"template"`
	PullStatus string `json:"pull_status"`
}

func (c *Client) CreateAgent(ctx context.Context, name string) (*HumanAgent, error) {
	var out HumanAgent
	err := c.doJSON(ctx, http.MethodPost, c.Human+"/human/agent", "", &HumanCreateAgent{Name: name}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteAgent(ctx context.Context, agentID string) error {
	return c.doJSON(ctx, http.MethodDelete, c.Human+"/human/agent/"+agentID, "", nil, nil)
}

func (c *Client) CreateSandfs(ctx context.Context, req HumanCreateSandfs) (*HumanSandfs, error) {
	var out HumanSandfs
	err := c.doJSON(ctx, http.MethodPost, c.Human+"/human/sandfs", "", &req, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteSandfs(ctx context.Context, sandfsID string) error {
	return c.doJSON(ctx, http.MethodDelete, c.Human+"/human/sandfs/"+sandfsID, "", nil, nil)
}

// HumanStats is the subset of GET /human/stats the harness reads.
// active_sandfs is reported per node, not in totals.
type HumanStats struct {
	Totals struct {
		CleanVMs int `json:"clean_vms"`
		TotalVMs int `json:"total_vms"`
	} `json:"totals"`
	Gateways []struct {
		Nodes []struct {
			ActiveSandfs    int `json:"active_sandfs"`
			RecycleTriggers int `json:"recycle_triggers"`
		} `json:"nodes"`
	} `json:"gateways"`
}

// ActiveSandfs sums the per-node active (mounted or leased) SandFS count.
func (s *HumanStats) ActiveSandfs() int {
	n := 0
	for _, g := range s.Gateways {
		for _, node := range g.Nodes {
			n += node.ActiveSandfs
		}
	}
	return n
}

func (c *Client) Stats(ctx context.Context) (*HumanStats, error) {
	var out HumanStats
	if err := c.doJSON(ctx, http.MethodGet, c.Human+"/stats", "", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
