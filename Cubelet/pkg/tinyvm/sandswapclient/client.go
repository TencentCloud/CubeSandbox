// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package sandswapclient is Cubelet's client for the node-local Sandswap
// gateway's human API: the control-plane half (agent and SandFS lifecycle)
// that the tinyvm runtime uses to create and destroy sandboxes. The
// command/file half (the agent API) is spoken by the node facade, not by
// Cubelet.
//
// Wire shapes follow docs/reference/human-api.md in the Sandswap repository.
// Sandswap is deployed beside Cubelet and reached over plain HTTP on the
// node; nothing here links Sandswap code.
package sandswapclient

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

// Client talks to one Sandswap gateway's human API. Connections are kept
// alive; create and destroy are the only callers and they are rare.
type Client struct {
	humanURL string
	token    string
	hc       *http.Client
}

// New returns a client for the human API at humanURL. token, when not
// empty, is sent as a Bearer credential on every call (deployments that do
// not run the gateway with -allow-anonymous-human).
func New(humanURL, token string) *Client {
	return &Client{
		humanURL: strings.TrimRight(humanURL, "/"),
		token:    strings.TrimSpace(token),
		hc: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:          4,
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       90 * time.Second,
				MaxConnsPerHost:       8,
				ResponseHeaderTimeout: 30 * time.Second,
			},
		},
	}
}

// APIError is a structured error returned by the gateway.
type APIError struct {
	Status       int
	Code         string
	Message      string
	Retryable    bool
	RetryAfterMS int
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s (http %d, code %s)", e.Message, e.Status, e.Code)
	}
	return fmt.Sprintf("%s (http %d)", e.Message, e.Status)
}

// IsNotFound reports whether the gateway answered 404 for the object.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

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

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.humanURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return parseAPIError(resp.StatusCode, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Agent is the response of POST /human/agent. APIKey is returned exactly
// once, at creation.
type Agent struct {
	AgentID string `json:"agent_id"`
	APIKey  string `json:"api_key"`
	Name    string `json:"name"`
}

// CreateAgent creates the Sandswap agent a sandbox authenticates as. One
// agent per sandbox keeps sandboxes separate on the Sandswap side as well.
func (c *Client) CreateAgent(ctx context.Context, name string) (*Agent, error) {
	var out Agent
	err := c.do(ctx, http.MethodPost, "/human/agent", map[string]string{"name": name}, &out)
	if err != nil {
		return nil, err
	}
	if out.AgentID == "" || out.APIKey == "" {
		return nil, fmt.Errorf("sandswap gateway returned an agent without id or api key")
	}
	return &out, nil
}

// DeleteAgent removes an agent. A missing agent is not an error.
func (c *Client) DeleteAgent(ctx context.Context, agentID string) error {
	err := c.do(ctx, http.MethodDelete, "/human/agent/"+agentID, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// CreateSandfs is the body of POST /human/sandfs. Template is a Sandswap
// template ref ("name:version"); Mode is "overlay" (read-only template plus
// a private workspace) or "flat".
type CreateSandfs struct {
	AgentID  string `json:"agent_id"`
	Name     string `json:"name"`
	Template string `json:"template"`
	Mode     string `json:"mode"`
	VCPUs    uint32 `json:"vcpus,omitempty"`
	MemoryMB uint64 `json:"memory_mb,omitempty"`
}

// Sandfs is the response of POST /human/sandfs.
type Sandfs struct {
	SandfsID   string `json:"sandfs_id"`
	AgentID    string `json:"agent_id"`
	RootfsPath string `json:"rootfs_path"`
	Template   string `json:"template"`
	PullStatus string `json:"pull_status"`
}

// CreateSandfs creates the sandbox's persistent filesystem. With an overlay
// template this is a metadata operation: no template bytes are copied.
func (c *Client) CreateSandfs(ctx context.Context, req CreateSandfs) (*Sandfs, error) {
	if req.Mode == "" {
		req.Mode = "overlay"
	}
	var out Sandfs
	if err := c.do(ctx, http.MethodPost, "/human/sandfs", &req, &out); err != nil {
		return nil, err
	}
	if out.SandfsID == "" {
		return nil, fmt.Errorf("sandswap gateway returned a sandfs without an id")
	}
	return &out, nil
}

// DeleteSandfs removes a SandFS. The gateway drains any mount first; a
// missing SandFS is not an error, so destroy can be retried.
func (c *Client) DeleteSandfs(ctx context.Context, sandfsID string) error {
	err := c.do(ctx, http.MethodDelete, "/human/sandfs/"+sandfsID, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}
