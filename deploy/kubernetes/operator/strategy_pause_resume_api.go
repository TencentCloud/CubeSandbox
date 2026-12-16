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
	"os"
	"strings"
	"sync"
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

type upgradeSandbox struct {
	ID           string `json:"sandbox_id"`
	Status       int    `json:"status"`
	Backend      string `json:"backend"`
	PauseStatus  string `json:"pause_status"`
	RemoteStatus string `json:"remote_status"`
}

type upgradeAPI struct {
	client *http.Client
	ops    string
	master string
}

type apiStatus int

func (status apiStatus) Error() string { return fmt.Sprintf("HTTP %d", status) }

type masterStatus struct {
	Code    int    `json:"ret_code"`
	Message string `json:"ret_msg"`
	Reason  string `json:"ret_reason"`
}

func (status *masterStatus) Error() string {
	return fmt.Sprintf("CubeMaster returned %d: %s", status.Code, status.Message)
}

type cachedToken struct {
	path string
	val  string
	ok   bool
	at   time.Time
}

var (
	cpTokenTTL   = 30 * time.Second
	cpTokenMu    sync.RWMutex
	cpTokenCache cachedToken
)

func firstToken(raw string) string {
	for _, part := range strings.Split(raw, ",") {
		if tok := strings.TrimSpace(part); tok != "" {
			return tok
		}
	}
	return ""
}

func resolveToken(c cachedToken) string {
	if c.ok {
		return firstToken(c.val)
	}
	return firstToken(os.Getenv("CUBE_CONTROL_PLANE_TOKEN"))
}

func controlPlaneToken() string {
	path := strings.TrimSpace(os.Getenv("CUBE_CONTROL_PLANE_TOKEN_FILE"))
	if path == "" {
		return firstToken(os.Getenv("CUBE_CONTROL_PLANE_TOKEN"))
	}
	if cpTokenTTL > 0 {
		cpTokenMu.RLock()
		c := cpTokenCache
		cpTokenMu.RUnlock()
		if c.path == path && time.Since(c.at) < cpTokenTTL {
			return resolveToken(c)
		}
	}
	cpTokenMu.Lock()
	defer cpTokenMu.Unlock()
	if cpTokenTTL > 0 && cpTokenCache.path == path && time.Since(cpTokenCache.at) < cpTokenTTL {
		return resolveToken(cpTokenCache)
	}
	now := time.Now()
	if data, err := os.ReadFile(path); err == nil {
		cpTokenCache = cachedToken{path: path, val: strings.TrimSpace(string(data)), ok: true, at: now}
	} else if cpTokenCache.path != path {
		cpTokenCache = cachedToken{path: path, at: now}
	} else {
		cpTokenCache.at = now
	}
	return resolveToken(cpTokenCache)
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
	if tok := controlPlaneToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := api.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiStatus(resp.StatusCode)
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

func (api upgradeAPI) isolate(ctx context.Context, name string, disabled bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	method := http.MethodDelete
	var payload any
	if disabled {
		method = http.MethodPut
		payload = map[string]string{"detail": "cube-node-operator pause-resume upgrade"}
	}
	return api.request(ctx, method, api.ops+"/internal/v1/nodes/"+url.PathEscape(name)+"/isolation", payload, nil)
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
	var result struct {
		Ret *masterStatus `json:"ret"`
	}
	request := map[string]string{"requestID": rand.Text(), "sandbox_id": id, "action": action}
	if err := api.request(ctx, http.MethodPost, api.master+"/cube/sandbox/update", request, &result); err != nil {
		return err
	}
	return checkMaster(result.Ret)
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
