// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// JupyterPort hosts the code-interpreter (`/execute`), while EnvdPort hosts the
// envd data-plane RPCs (commands, files, filesystem, pty). They mirror the
// Python/Node SDKs (JUPYTER_PORT=49999, ENVD_PORT=49983); routing an envd RPC
// to JupyterPort returns 404.
const (
	JupyterPort = 49999
	EnvdPort    = 49983
)

func (s *Sandbox) GetHost(port int) string {
	domain := s.Domain
	if domain == "" && s.client != nil {
		domain = s.client.config.SandboxDomain
	}
	return fmt.Sprintf("%d-%s.%s", port, s.SandboxID, domain)
}

func (s *Sandbox) addTrafficTokenHeaders(req *http.Request) {
	if s.TrafficAccessToken == "" {
		return
	}
	req.Header.Set("e2b-traffic-access-token", s.TrafficAccessToken)
	req.Header.Set("cube-traffic-access-token", s.TrafficAccessToken)
}

func (s *Sandbox) GetInfo(ctx context.Context) (*SandboxInfo, error) {
	if err := s.ensureClient(); err != nil {
		return nil, err
	}

	var info SandboxInfo
	path := "/sandboxes/" + url.PathEscape(s.SandboxID)
	if err := s.client.doJSON(ctx, http.MethodGet, path, nil, &info, http.StatusOK); err != nil {
		return nil, err
	}
	return &info, nil
}

// IsRunning reports whether the sandbox is currently running, matching E2B's
// is_running API. It checks the control-plane state first so a paused sandbox
// is answered without a data-plane probe (which would trigger auto-resume).
func (s *Sandbox) IsRunning(ctx context.Context) (bool, error) {
	info, err := s.GetInfo(ctx)
	if err != nil {
		if errors.Is(err, ErrSandboxNotFound) {
			return false, nil
		}
		return false, err
	}
	if info.State == "paused" || info.State == "pausing" {
		return false, nil
	}

	// Bound the probe so a half-open connection can't hang for proxy's 7206s.
	ctx, cancel := context.WithTimeout(ctx, s.client.config.RequestTimeout)
	defer cancel()

	req, err := s.newEnvdRequest(ctx, http.MethodGet, "/health", nil, nil)
	if err != nil {
		return false, err
	}
	resp, err := s.client.dataHTTP.Do(req)
	if err != nil {
		// Unreachable proxy / stale socket — sandbox not reachable.
		return false, nil
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGone:
		return false, nil
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return false, apiErrorFromResponse(resp)
	}
	return true, nil
}

// GetExposedPortEndpoint returns the hostIP:hostPort endpoint of a
// template-declared exposed port. The endpoint works identically for
// off-node, host-side, and in-sandbox callers (same-node sandbox callers are
// served by CubeVS hairpin). The deployment must enable host-port endpoint
// lookup (CUBE_API_ALLOW_GET_HOST_PORT=true); it is off by default and the
// call then fails with ErrAuthentication (HTTP 403).
// It fails with a not-found error while the sandbox has no endpoint (paused,
// or its address was reassigned). The endpoint changes on every pause/resume
// and after a node restart, so do not cache it. Dialing it directly bypasses
// CubeProxy's routing and traffic-token checks; authenticate at the
// application layer.
func (s *Sandbox) GetExposedPortEndpoint(ctx context.Context, port int) (string, error) {
	if err := s.ensureClient(); err != nil {
		return "", err
	}

	path := fmt.Sprintf("/sandboxes/%s/exposed-ports/%d", url.PathEscape(s.SandboxID), port)
	var endpoint struct {
		Endpoint string `json:"endpoint"`
	}
	if err := s.client.doJSON(ctx, http.MethodGet, path, nil, &endpoint, http.StatusOK); err != nil {
		return "", err
	}
	return endpoint.Endpoint, nil
}

func (s *Sandbox) Pause(ctx context.Context, opts PauseOptions) error {
	if err := s.ensureClient(); err != nil {
		return err
	}

	path := "/sandboxes/" + url.PathEscape(s.SandboxID) + "/pause"
	if err := s.client.doJSON(ctx, http.MethodPost, path, nil, nil, http.StatusOK, http.StatusNoContent); err != nil {
		return err
	}
	if !pauseShouldWait(opts) {
		return nil
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	interval := opts.Interval
	if interval < 0 {
		interval = 0
	}
	if interval == 0 {
		interval = time.Second
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		info, err := s.GetInfo(ctx)
		if err != nil {
			return err
		}
		if info.State == "paused" {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("sandbox %q did not reach 'paused' state within %s", s.SandboxID, timeout)
		case <-ticker.C:
		}
	}
}

// WaitPauseRemoteReady polls GetInfo until the paused sandbox's
// PauseRemoteStatus becomes "ready". It returns an error if the sandbox is not
// paused/pausing, has no PauseRemoteStatus (e.g. local-only backend), reports
// "failed", or times out (default 300s when timeout <= 0).
func (s *Sandbox) WaitPauseRemoteReady(ctx context.Context, timeout, interval time.Duration) (*SandboxInfo, error) {
	if err := s.ensureClient(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	if interval <= 0 {
		interval = time.Second
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastStatus string
	for {
		info, err := s.GetInfo(ctx)
		if err != nil {
			return nil, err
		}
		switch info.State {
		case "paused":
			status := strings.ToLower(strings.TrimSpace(info.PauseRemoteStatus))
			switch status {
			case "":
				return nil, fmt.Errorf("sandbox %q is paused without pauseRemoteStatus (backend=%q); remote pause replication may be unavailable", s.SandboxID, info.Backend)
			case "ready":
				return info, nil
			case "failed":
				return nil, fmt.Errorf("sandbox %q pause remote upload failed (pauseSnapshotID=%q)", s.SandboxID, info.PauseSnapshotID)
			default:
				lastStatus = status
			}
		case "pausing":
			lastStatus = "pausing"
		default:
			return nil, fmt.Errorf("sandbox %q is in state %q, expected 'paused' or 'pausing'", s.SandboxID, info.State)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("sandbox %q pauseRemoteStatus did not reach 'ready' within %s (last status: %q)", s.SandboxID, timeout, lastStatus)
		case <-ticker.C:
		}
	}
}

// Resume resumes a paused sandbox.
//
// Deprecated: use Client.Connect instead, which auto-resumes paused sandboxes
// and returns a fresh Sandbox instance.
// The timeout is optional; nil omits it. See docs/guide/lifecycle.md.
// A resume that takes longer than one request continues on the server, and
// Resume keeps calling until it settles: up to ctx's deadline, or about 12
// minutes when ctx has none.
func (s *Sandbox) Resume(ctx context.Context, timeout *time.Duration) error {
	if err := s.ensureClient(); err != nil {
		return err
	}

	path := "/sandboxes/" + url.PathEscape(s.SandboxID) + "/resume"
	payload := map[string]any{}
	if timeout != nil {
		payload["timeout"] = timeoutPayloadSeconds(*timeout)
	}
	// A resume that outlasts one request is answered 202 and keeps running on
	// the server; calling again waits for it and returns its result.
	sawAccepted, err := s.client.postUntilSettled(ctx, path, payload, nil, true, http.StatusOK, http.StatusCreated, http.StatusNoContent)
	if err == nil || !sawAccepted {
		return err
	}
	// After a 202, another caller may have collected the background result
	// first, so this call sees "already running". 409 also means no
	// capacity, so it only counts when the sandbox is running.
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
		if info, infoErr := s.GetInfo(ctx); infoErr == nil && info.State == "running" {
			return nil
		}
	}
	return err
}

// AttachVolume mounts an existing plugin volume into this running sandbox
// (POST /sandboxes/:id/volumes).
//
// path must be an absolute container path below "/". Sending the same volume,
// path, and read-only flag again succeeds. A different path or flag is rejected.
//
// A missing volume is ErrVolumeNotFound. A missing sandbox is ErrSandboxNotFound.
// 409 means the sandbox is paused, not running, or the shim cannot hot-plug.
//
// The call uses a 160s budget so it is not cut off by the 30s control-plane
// default while CubeAPI waits up to 120s.
func (s *Sandbox) AttachVolume(ctx context.Context, volumeID, path string, readOnly bool) error {
	if err := s.ensureClient(); err != nil {
		return err
	}
	volumeID = strings.TrimSpace(volumeID)
	path = strings.TrimSpace(path)
	if err := validateVolumeID(volumeID); err != nil {
		return err
	}
	if err := validateAttachPath(path); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, attachVolumeRequestTimeout)
		defer cancel()
	}
	httpClient := *s.client.controlHTTP
	httpClient.Timeout = 0
	reqPath := "/sandboxes/" + url.PathEscape(s.SandboxID) + "/volumes"
	payload := map[string]any{
		"volumeID": volumeID,
		"path":     path,
		"readOnly": readOnly,
	}
	return s.client.doJSONWith(&httpClient, ctx, http.MethodPost, reqPath, payload, nil, http.StatusNoContent)
}

const attachVolumeRequestTimeout = 160 * time.Second

func validateAttachPath(path string) error {
	if path == "" || !strings.HasPrefix(path, "/") || path == "/" || strings.ContainsRune(path, 0) {
		return fmt.Errorf("cubesandbox: container path must be an absolute path below /")
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("cubesandbox: container path must not contain '.' or '..'")
		}
	}
	return nil
}

// SetTimeout updates the sandbox idle timeout (POST /sandboxes/:id/timeout).
//
// Positive values set a new TTL in seconds. Zero requests immediate expiry.
// NeverTimeout (-1) disables idle timeout entirely. Sub-second durations are
// rounded up because the wire protocol uses integer seconds. Values other
// than NeverTimeout that are < 0 are rejected with a descriptive error.
//
// Errors wrap ErrSandboxNotFound (404) or an *APIError for other HTTP errors.
//
// See docs/guide/lifecycle.md for timeout semantics.
func (s *Sandbox) SetTimeout(ctx context.Context, timeout time.Duration) error {
	if err := s.ensureClient(); err != nil {
		return err
	}
	if timeout < 0 && timeout != NeverTimeout {
		return fmt.Errorf("cubesandbox: timeout must be >= 0 or NeverTimeout (-1), got %v", timeout)
	}

	seconds := timeoutPayloadSeconds(timeout)
	path := "/sandboxes/" + url.PathEscape(s.SandboxID) + "/timeout"
	payload := map[string]any{"timeout": seconds}
	return s.client.doJSON(ctx, http.MethodPost, path, payload, nil, http.StatusNoContent)
}

// UpdateNetwork replaces the sandbox's egress policy.
//
// network is the complete desired policy, not a patch: a field left at its zero
// value clears whatever the sandbox currently has.
//
// The new policy applies to established connections as well as new ones — a
// connection it no longer permits is reset rather than left running.
//
// Errors wrap ErrSandboxNotFound (404) or an *APIError for other HTTP errors,
// including 409 when the sandbox is not running.
func (s *Sandbox) UpdateNetwork(ctx context.Context, network UpdateNetworkOptions) error {
	if err := s.ensureClient(); err != nil {
		return err
	}
	internetAccessDisabled := network.AllowInternetAccess != nil && !*network.AllowInternetAccess
	payload, err := buildNetworkPayload(network.NetworkOptions, internetAccessDisabled)
	if err != nil {
		return err
	}
	if payload == nil {
		payload = map[string]any{}
	}
	if network.AllowInternetAccess != nil {
		payload["allowInternetAccess"] = *network.AllowInternetAccess
	}
	path := "/sandboxes/" + url.PathEscape(s.SandboxID) + "/network"
	return s.client.doJSON(ctx, http.MethodPut, path, payload, nil, http.StatusNoContent)
}

func (s *Sandbox) Kill(ctx context.Context) error {
	if err := s.ensureClient(); err != nil {
		return err
	}

	path := "/sandboxes/" + url.PathEscape(s.SandboxID)
	if err := s.client.doJSON(ctx, http.MethodDelete, path, nil, nil, http.StatusOK, http.StatusNoContent); err != nil {
		return err
	}
	if s.cloneCleanup != nil {
		s.cloneCleanup.release(ctx, s.SandboxID)
	}
	return nil
}

// Close releases idle HTTP connections used by this sandbox's client. It does
// not pause or kill the remote sandbox.
//
// Deprecated: use Client.Close for SDK client cleanup. Use Sandbox.Kill or
// Sandbox.Pause for remote sandbox lifecycle.
func (s *Sandbox) Close() error {
	if s == nil || s.client == nil {
		return nil
	}
	return s.client.Close()
}

func (s *Sandbox) RunCode(ctx context.Context, code string, opts RunCodeOptions) (*Execution, error) {
	if err := s.ensureClient(); err != nil {
		return nil, err
	}

	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	payload := map[string]any{
		"code":     code,
		"language": nil,
		"env_vars": nil,
	}
	if opts.Language != "" {
		payload["language"] = opts.Language
	}
	if opts.Envs != nil {
		payload["env_vars"] = opts.Envs
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.client.config.ProxyScheme+"://"+s.GetHost(JupyterPort)+"/execute", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	s.addTrafficTokenHeaders(req)

	resp, err := s.client.dataHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, apiErrorFromStatus(resp.StatusCode, fmt.Sprintf("execute failed: HTTP %d", resp.StatusCode))
	}

	execution := &Execution{}
	if err := parseStream(resp.Body, execution, opts); err != nil {
		return nil, err
	}
	return execution, nil
}

func (s *Sandbox) Commands() *Commands {
	return &Commands{starter: s}
}

func (s *Sandbox) Files() *Files {
	return &Files{reader: s, writer: s, filer: s}
}

func (s *Sandbox) ensureClient() error {
	if s == nil || s.client == nil {
		return fmt.Errorf("sandbox is not attached to a client")
	}
	return nil
}

func pauseShouldWait(opts PauseOptions) bool {
	return opts.Wait == nil || *opts.Wait
}
