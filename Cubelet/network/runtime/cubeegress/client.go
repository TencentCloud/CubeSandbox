// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeegress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultPushTimeout is the per-call timeout when no override is supplied.
// Conservative bound for a loopback HTTP call against an OpenResty admin
// listener that does cheap shared-dict operations; if it ever exceeds
// this, something is genuinely wrong.
const DefaultPushTimeout = 2 * time.Second

// ErrNotConfigured indicates the client has no admin URL configured. The
// callers (push site at EnsureNetwork, delete site at ReleaseNetwork)
// treat this as "skip silently" — preserves the existing dev-mode where
// CubeEgress simply isn't deployed.
var ErrNotConfigured = errors.New("cubeegress: admin URL not configured")

// PermanentError wraps a 4xx response from the admin API. The retry
// loop should NOT retry these — the request is malformed and a re-PUT
// of the same body will fail the same way. Operators learn about it via
// the WARN log emitted at the call site.
type PermanentError struct {
	Status int
	Body   string
}

func (e *PermanentError) Error() string {
	return fmt.Sprintf("cubeegress: %d %s", e.Status, e.Body)
}

// IsPermanent reports whether err is a PermanentError. The retry loop
// uses this to short-circuit.
func IsPermanent(err error) bool {
	var pe *PermanentError
	return errors.As(err, &pe)
}

// IsNotFound reports whether err is a 404 response from the admin API.
func IsNotFound(err error) bool {
	var pe *PermanentError
	return errors.As(err, &pe) && pe.Status == http.StatusNotFound
}

// Client speaks the subset of CubeEgress's /admin/v1 we need:
// PUT /policies/<ip> (full replace), DELETE /policies/<ip>, and
// GET /policies/<ip> for checking both proxy subsystems and verifying deletes,
// and GET /ready for the node-wide reconciliation preflight.
//
// Loopback only: by convention adminURL is http://127.0.0.1:9091, so
// this connects over a localhost TCP socket. No keepalive pool is
// shared across sandboxes — egress-policy mutations are infrequent
// (one per sandbox lifetime) and the cost of a fresh connection is
// noise next to tap allocation.
type Client struct {
	adminURL string
	timeout  time.Duration
	httpc    *http.Client
}

// New returns a Client configured to talk to adminURL with the given
// per-call timeout. Empty adminURL is allowed; methods on the returned
// client return ErrNotConfigured so the caller can detect dev mode.
func New(adminURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultPushTimeout
	}
	return &Client{
		adminURL: strings.TrimRight(adminURL, "/"),
		timeout:  timeout,
		httpc: &http.Client{
			Timeout: timeout,
			// No transport tweaks: the default http.Transport pools
			// idle conns and is fine for loopback. We bound a single
			// call via the per-request context.
		},
	}
}

// Configured reports whether the client has an admin URL. Use it before
// PutPolicy/DeletePolicy when the caller wants to no-op silently rather
// than receive ErrNotConfigured.
func (c *Client) Configured() bool {
	return c != nil && c.adminURL != ""
}

// Ready checks both HTTP and stream bootstrap, not individual policy versions.
func (c *Client) Ready(ctx context.Context) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	return c.do(ctx, http.MethodGet, "/admin/v1/ready", nil)
}

// SandboxID distinguishes stable audit identity from a reusable sandbox IP.
type SandboxID string

// PutPolicy renders in into the wire shape and uploads it to the
// admin API at PUT /admin/v1/policies/<sandboxIP>. Returns nil on
// 200 OK, a *PermanentError on 4xx, or a generic error on transport
// failures / 5xx (the maintenance loop retries those).
//
// policy_id uses sandboxID because sandbox IPs can be reused.
func (c *Client) PutPolicy(ctx context.Context, sandboxIP string, sandboxID SandboxID, in *PolicyInput) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	if err := validateSandboxIP(sandboxIP); err != nil {
		return err
	}
	body, err := RenderEgressPolicy(string(sandboxID), in)
	if err != nil {
		return err
	}
	if body == nil {
		return nil
	}
	return c.do(ctx, http.MethodPut, "/admin/v1/policies/"+sandboxIP, body)
}

func (c *Client) GetPolicy(ctx context.Context, sandboxIP string) (PolicyStatus, error) {
	var status PolicyStatus
	if !c.Configured() {
		return status, ErrNotConfigured
	}
	if err := validateSandboxIP(sandboxIP); err != nil {
		return status, err
	}
	err := c.request(ctx, http.MethodGet, "/admin/v1/policies/"+sandboxIP, nil, &status)
	return status, err
}

// DeletePolicy removes the policy for sandboxIP from CubeEgress.
// CubeEgress's DELETE is idempotent (lua/policy.lua), so a 200 with a
// nonexistent IP is normal — happens whenever a sandbox without rules
// is released.
func (c *Client) DeletePolicy(ctx context.Context, sandboxIP string, version PolicyVersion) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	if err := validateSandboxIP(sandboxIP); err != nil {
		return err
	}
	path := "/admin/v1/policies/" + sandboxIP
	if version.PolicyID != "" {
		// An unversioned legacy policy still has an owner. Keep that guard
		// even when there is no numeric revision to send.
		path += "?policy_id=" + url.QueryEscape(version.PolicyID)
		if version.Revision != 0 {
			path += fmt.Sprintf("&revision=%d", version.Revision)
		}
	}
	return c.do(ctx, http.MethodDelete, path, nil)
}

// VerifyPolicyAbsent confirms that CubeEgress no longer has policy for
// sandboxIP. Cleanup uses it after DELETE so a transient admin failure cannot
// let an old policy survive until the IP is reused.
func (c *Client) VerifyPolicyAbsent(ctx context.Context, sandboxIP string) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	if err := validateSandboxIP(sandboxIP); err != nil {
		return err
	}
	err := c.do(ctx, http.MethodGet, "/admin/v1/policies/"+sandboxIP, nil)
	if IsNotFound(err) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("cubeegress: policy for %s still exists", sandboxIP)
	}
	return err
}

// do performs one bounded HTTP request and classifies responses for retry
// policy: 2xx success, 4xx permanent caller/configuration error, 5xx/transport
// transient error.
func (c *Client) do(ctx context.Context, method, path string, body []byte) error {
	return c.request(ctx, method, path, body, nil)
}

func (c *Client) request(ctx context.Context, method, path string, body []byte, status *PolicyStatus) error {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.adminURL+path, reader)
	if err != nil {
		return fmt.Errorf("cubeegress: build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return fmt.Errorf("cubeegress: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if status != nil {
			if err := json.NewDecoder(resp.Body).Decode(status); err != nil {
				return fmt.Errorf("cubeegress: decode policy status: %w", err)
			}
		}
		// Drain so the HTTP/1.1 connection can be reused.
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return &PermanentError{Status: resp.StatusCode, Body: strings.TrimSpace(string(respBody))}
	}
	return fmt.Errorf("cubeegress: %s %s: %d %s",
		method, path, resp.StatusCode, strings.TrimSpace(string(respBody)))
}

// validateSandboxIP makes sure we don't accidentally pump a stray
// "../foo" or empty string into the URL path. CubeEgress's admin
// router itself rejects anything that doesn't match its IPv4 regex,
// but we'd rather fail before the round trip — and we keep the
// validation simple (presence + no path-meaningful chars), since the
// caller is always our own code feeding state.SandboxIP.
func validateSandboxIP(s string) error {
	if s == "" {
		return errors.New("cubeegress: sandbox_ip is empty")
	}
	if strings.ContainsAny(s, "/?#") {
		return fmt.Errorf("cubeegress: sandbox_ip contains URL-meaningful characters: %q", s)
	}
	// We use url.PathEscape under the hood for the standard library
	// req construction, but verify the input is clean rather than
	// silently massaging it — a sandbox IP with weird characters is
	// a bug upstream, not something to paper over.
	if escaped := url.PathEscape(s); escaped != s {
		return fmt.Errorf("cubeegress: sandbox_ip not URL-clean: %q", s)
	}
	return nil
}
