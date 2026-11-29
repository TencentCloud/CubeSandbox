// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package facade is the Phase 0 prototype of an envd-compatible data plane
// for Sandswap-backed sandboxes.
//
// It speaks the exact HTTP/Connect surface the E2B and CubeSandbox SDKs use
// against envd inside a sandbox (process.Process/Start, filesystem.Filesystem
// /*, GET|POST /files, GET /health) and turns every call into a Sandswap
// gateway agent-API request (/agent/execute, /agent/file). The SDK is not
// modified: CubeProxy routes "<port>-<sandboxID>.<domain>" to this listener
// exactly as it routes to envd today.
//
// Phase 0 scope (see prototypes/sandswap-facade/README.md):
//   - sandbox id -> SandFS binding comes from Cubelet's operation socket
//     (GET /tinyvm/binding/{id}) and is cached for the sandbox's lifetime;
//   - per-command env vars and cwd are applied by shell preamble because the
//     warden does not yet accept them on the wire;
//   - file APIs cover /workspace only (the Sandswap file API is workspace
//     relative); PTY, stdin, incremental streaming and watch are refused with
//     "unimplemented".
package facade

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Binding is what the facade needs to act as one sandbox.
type Binding struct {
	// SandfsID addresses the sandbox's persistent filesystem.
	SandfsID string `json:"sandfs_id"`
	// APIKey authenticates the Sandswap agent that owns the SandFS.
	APIKey string `json:"api_key"`
	// EnvdAccessToken, when set, must match the SDK's X-Access-Token header.
	EnvdAccessToken string `json:"envd_access_token,omitempty"`
}

// BindingFetcher resolves one sandbox's binding from wherever the node keeps
// it. found=false means the sandbox does not exist (a 404, cached as absent);
// a non-nil error means the lookup itself failed (do not cache).
type BindingFetcher interface {
	Fetch(ctx context.Context, sandboxID string) (b Binding, found bool, err error)
}

// BindingLookup is the Server's view of the binding source.
type BindingLookup interface {
	Lookup(ctx context.Context, sandboxID string) (b Binding, found bool, err error)
}

// CubeletFetcher asks the Cubelet on this node for a tinyvm sandbox's binding
// over its operation socket. The socket is local; the agent API key never
// leaves the node.
type CubeletFetcher struct {
	socketPath string
	hc         *http.Client
}

// NewCubeletFetcher dials socketPath for every lookup, with a per-lookup
// timeout. Connections are kept alive across lookups.
func NewCubeletFetcher(socketPath string, timeout time.Duration) *CubeletFetcher {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	}
	return &CubeletFetcher{socketPath: socketPath, hc: &http.Client{Transport: tr, Timeout: timeout}}
}

type cubeletBindingResponse struct {
	SandfsID    string `json:"sandfs_id"`
	AgentID     string `json:"agent_id"`
	APIKey      string `json:"api_key"`
	SandboxIP   string `json:"sandbox_ip"`
	FacadePort  string `json:"facade_port"`
	SandboxID   string `json:"sandbox_id"`
	TemplateID  string `json:"template_id"`
	TemplateRef string `json:"sandswap_template"`
}

func (f *CubeletFetcher) Fetch(ctx context.Context, sandboxID string) (Binding, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://cubelet/tinyvm/binding/"+url.PathEscape(sandboxID), nil)
	if err != nil {
		return Binding{}, false, err
	}
	resp, err := f.hc.Do(req)
	if err != nil {
		return Binding{}, false, fmt.Errorf("cubelet binding lookup %s: %w", f.socketPath, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var out cubeletBindingResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
			return Binding{}, false, fmt.Errorf("cubelet binding lookup: decode: %w", err)
		}
		if strings.TrimSpace(out.SandfsID) == "" {
			return Binding{}, false, fmt.Errorf("cubelet binding lookup: response has no sandfs_id")
		}
		return Binding{SandfsID: out.SandfsID, APIKey: out.APIKey}, true, nil
	case http.StatusNotFound:
		return Binding{}, false, nil
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return Binding{}, false, fmt.Errorf("cubelet binding lookup: http %d: %s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// BindingResolver caches bindings for the life of a sandbox. A binding never
// changes while the sandbox exists, so the Cubelet round trip happens once per
// sandbox (first command); later commands read the process's memory. A 404
// evicts the entry so a deleted-then-recreated id is looked up again, and the
// TTL bounds the damage of any stale answer.
type BindingResolver struct {
	fetcher BindingFetcher
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]cachedBinding
}

type cachedBinding struct {
	b       Binding
	expires time.Time
}

func NewBindingResolver(fetcher BindingFetcher, ttl time.Duration) *BindingResolver {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &BindingResolver{fetcher: fetcher, ttl: ttl, now: time.Now, cache: map[string]cachedBinding{}}
}

func (r *BindingResolver) Lookup(ctx context.Context, sandboxID string) (Binding, bool, error) {
	now := r.now()
	r.mu.Lock()
	if entry, ok := r.cache[sandboxID]; ok && now.Before(entry.expires) {
		r.mu.Unlock()
		return entry.b, true, nil
	}
	r.mu.Unlock()

	b, found, err := r.fetcher.Fetch(ctx, sandboxID)
	if err != nil {
		return Binding{}, false, err
	}
	r.mu.Lock()
	if !found {
		delete(r.cache, sandboxID)
	} else {
		r.cache[sandboxID] = cachedBinding{b: b, expires: now.Add(r.ttl)}
	}
	r.mu.Unlock()
	return b, found, nil
}

// BindingStore resolves sandbox ids from a JSON file. The layout is
// {"<sandboxID>": {"sandfs_id": "...", "api_key": "sk-...", ...}}. It is kept
// as the no-Cubelet fallback for local testing and as the Phase 0 mode.
type BindingStore struct {
	path string

	mu   sync.RWMutex
	m    map[string]Binding
	mod  time.Time
	size int64
}

func NewBindingStore(path string) *BindingStore {
	return &BindingStore{path: path, m: map[string]Binding{}}
}

// Fetch returns the binding for a sandbox, reloading the file when its mtime
// or size changed. A missing or unparsable file yields no bindings; the last
// good content is kept on a parse error.
func (s *BindingStore) Fetch(_ context.Context, sandboxID string) (Binding, bool, error) {
	s.mu.RLock()
	mod, size := s.mod, s.size
	b, ok := s.m[sandboxID]
	s.mu.RUnlock()
	if ok {
		if st, err := os.Stat(s.path); err == nil && st.ModTime() == mod && st.Size() == size {
			return b, true, nil
		}
	}
	s.reload()
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok = s.m[sandboxID]
	return b, ok, nil
}

// Lookup makes the file store usable directly as the Server's binding source.
func (s *BindingStore) Lookup(ctx context.Context, sandboxID string) (Binding, bool, error) {
	return s.Fetch(ctx, sandboxID)
}

func (s *BindingStore) reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := os.Stat(s.path)
	if err != nil {
		return
	}
	if st.ModTime() == s.mod && st.Size() == s.size {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var m map[string]Binding
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	s.m = m
	s.mod = st.ModTime()
	s.size = st.Size()
}
