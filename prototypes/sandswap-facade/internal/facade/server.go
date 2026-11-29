// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package facade

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/connect"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

// Server serves the envd-compatible data plane on top of Sandswap.
type Server struct {
	gw            *sandswap.Client
	bindings      BindingLookup
	retryBudget   time.Duration
	maxTimeoutSec int
	// LoginShell reproduces envd's "bash -l -c" argv when true. Off by
	// default: a Sandswap sandbox is not a login session, and sourcing
	// /etc/profile costs ~9 ms per command over virtio-fs on the test node.
	LoginShell bool
	// ExecArgv sends the SDK's cmd/args/envs/cwd as Sandswap's argv/env/cwd
	// (direct exec, no shell) instead of flattening them into a shell string.
	// On by default; false keeps the portable shell-string path for gateways
	// that predate the exec extras.
	ExecArgv bool
	// Timing logs per-request stage durations (binding lookup, gateway round
	// trip, total) when true. Off by default; used for measurements.
	Timing bool
	// AllowedSources, when non-empty, restricts requests to connections whose
	// remote IP is inside one of these networks. Empty accepts any source:
	// CubeProxy may reach the facade from a container-network address, and
	// only a local caller can reach the node-local sandbox addresses anyway.
	AllowedSources []*net.IPNet
	now            func() time.Time
}

// New builds a Server. retryBudget bounds how long retryable gateway errors
// (SANDBOX_CLEANING, NO_AVAILABLE_SANDBOX, ...) are retried before the call
// fails; maxTimeoutSec caps the per-command timeout the gateway accepts.
func New(gw *sandswap.Client, bindings BindingLookup, retryBudget time.Duration, maxTimeoutSec int) *Server {
	return &Server{gw: gw, bindings: bindings, retryBudget: retryBudget, maxTimeoutSec: maxTimeoutSec, ExecArgv: true, now: time.Now}
}

// ParseSources parses a comma-separated CIDR list (or bare IPs) for
// -allow-sources. An empty string means no restriction.
func ParseSources(raw string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !strings.Contains(item, "/") {
			ip := net.ParseIP(item)
			if ip == nil {
				return nil, errors.New("invalid source address " + item)
			}
			if ip4 := ip.To4(); ip4 != nil {
				item = ip4.String() + "/32"
			} else {
				item = ip.String() + "/128"
			}
		}
		_, network, err := net.ParseCIDR(item)
		if err != nil {
			return nil, err
		}
		out = append(out, network)
	}
	return out, nil
}

func (s *Server) sourceAllowed(remoteAddr string) bool {
	if len(s.AllowedSources) == 0 {
		return true
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, network := range s.AllowedSources {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// Handler returns the HTTP routing table. Every route other than /health
// requires a resolvable sandbox id (Host header or fallback header) and a
// binding for it.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /process.Process/Start", s.withSandbox(s.handleProcessStart))
	mux.HandleFunc("POST /process.Process/", s.withSandbox(func(w http.ResponseWriter, r *http.Request, b Binding) {
		connect.WriteError(w, http.StatusNotImplemented, connect.CodeUnimplemented,
			"not supported by sandswap-backed sandboxes: "+r.URL.Path)
	}))
	mux.HandleFunc("POST /filesystem.Filesystem/", s.withSandbox(s.handleFilesystem))
	mux.HandleFunc("GET /files", s.withSandbox(s.handleFilesGet))
	mux.HandleFunc("POST /files", s.withSandbox(s.handleFilesPost))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		connect.WriteError(w, http.StatusNotFound, connect.CodeNotFound, "no such route: "+r.URL.Path)
	})
	return mux
}

var hostSandboxRe = regexp.MustCompile(`^(\d+)-([^.]+)`)

// sandboxIDFromRequest extracts the sandbox id the way CubeProxy would route
// it: "<port>-<sandboxID>.<domain>" in the Host header, with the SDK's
// fixed-address fallback headers (E2b-Sandbox-Id / X-Sandbox-Id) after that.
func sandboxIDFromRequest(r *http.Request) string {
	// CubeProxy keeps the original Host for the envd port; with a
	// maskRequestHost template set it still exports it as X-Forwarded-Host.
	for _, host := range []string{r.Host, r.Header.Get("X-Forwarded-Host")} {
		if host != "" {
			if m := hostSandboxRe.FindStringSubmatch(host); m != nil {
				return m[2]
			}
		}
	}
	for _, h := range []string{"E2b-Sandbox-Id", "X-Sandbox-Id", "X-Sandbox-ID"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

type sandboxHandler func(w http.ResponseWriter, r *http.Request, b Binding)

// stageTimings travels with the request so the command handler can report the
// binding-lookup part of its latency.
type stageTimings struct {
	start   time.Time
	binding time.Duration
}

type stageTimingsKey struct{}

func (s *Server) withSandbox(next sandboxHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.sourceAllowed(r.RemoteAddr) {
			connect.WriteError(w, http.StatusForbidden, connect.CodePermissionDenied,
				"source "+r.RemoteAddr+" is not allowed to use the sandswap facade")
			return
		}
		id := sandboxIDFromRequest(r)
		if id == "" {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument,
				"cannot determine sandbox id: expected Host \"<port>-<sandboxID>.<domain>\" or E2b-Sandbox-Id")
			return
		}
		start := s.now()
		b, ok, err := s.bindings.Lookup(r.Context(), id)
		bindingDur := s.now().Sub(start)
		if err != nil {
			connect.WriteError(w, http.StatusServiceUnavailable, connect.CodeUnavailable,
				"binding lookup for sandbox "+id+" failed: "+connect.SanitizeMessage(err.Error()))
			return
		}
		if !ok {
			connect.WriteError(w, http.StatusNotFound, connect.CodeNotFound,
				"sandbox "+id+" has no sandswap binding (unknown or deleted sandbox)")
			return
		}
		if b.EnvdAccessToken != "" {
			if r.Header.Get("X-Access-Token") != b.EnvdAccessToken {
				connect.WriteError(w, http.StatusUnauthorized, connect.CodeUnauthenticated, "invalid access token")
				return
			}
		}
		ctx := context.WithValue(r.Context(), stageTimingsKey{}, &stageTimings{start: start, binding: bindingDur})
		next(w, r.WithContext(ctx), b)
	}
}

// logStageTimings prints one stage line when -timing is on.
func (s *Server) logStageTimings(ctx context.Context, op string, gateway time.Duration) {
	if !s.Timing {
		return
	}
	t, _ := ctx.Value(stageTimingsKey{}).(*stageTimings)
	if t == nil {
		log.Printf("timing op=%s gateway=%s", op, gateway)
		return
	}
	log.Printf("timing op=%s binding=%s gateway=%s total=%s",
		op, t.binding, gateway, s.now().Sub(t.start))
}

// retryCap bounds the sleep between retries of a retryable gateway error even
// when the gateway asks for a long wait (SANDBOX_CLEANING asks for 10s).
const retryCap = 200 * time.Millisecond

// execute runs one command through the gateway, retrying only errors the
// gateway labelled retryable and only while the budget lasts.
func (s *Server) execute(ctx context.Context, apiKey string, req sandswap.ExecuteRequest) (*sandswap.ExecuteResponse, error) {
	deadline := s.now().Add(s.retryBudget)
	for attempt := 0; ; attempt++ {
		resp, err := s.gw.Execute(ctx, apiKey, req)
		if err == nil {
			return resp, nil
		}
		var apiErr *sandswap.APIError
		if !errors.As(err, &apiErr) || !apiErr.IsRetryable() || !s.now().Add(retryCap).Before(deadline) {
			return nil, err
		}
		wait := time.Duration(apiErr.RetryAfterMS) * time.Millisecond
		if wait <= 0 || wait > retryCap {
			wait = retryCap
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// timeoutSeconds derives the command timeout from Connect-Timeout-Ms, clamped
// to the gateway's maximum. Without the header the SDK means "no deadline";
// the sync path cannot honor that, so the gateway's maximum is used rather
// than its 30 s default (anything longer needs the background-exec path).
func (s *Server) timeoutSeconds(r *http.Request) int {
	ms, err := strconv.Atoi(strings.TrimSpace(r.Header.Get("Connect-Timeout-Ms")))
	if err != nil || ms <= 0 {
		return s.maxTimeoutSec
	}
	secs := (ms + 999) / 1000
	if secs > s.maxTimeoutSec {
		secs = s.maxTimeoutSec
	}
	return secs
}

// writeSandswapError maps a gateway/warden error onto a Connect unary error.
func writeSandswapError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sandswap.ErrNotFound):
		connect.WriteError(w, http.StatusNotFound, connect.CodeNotFound, connect.SanitizeMessage(err.Error()))
	case isStatus(err, http.StatusRequestEntityTooLarge):
		connect.WriteError(w, http.StatusRequestEntityTooLarge, connect.CodeResourceExhausted, connect.SanitizeMessage(err.Error()))
	case isRetryable(err):
		connect.WriteError(w, http.StatusServiceUnavailable, connect.CodeUnavailable, connect.SanitizeMessage(err.Error()))
	case isStatus(err, http.StatusBadRequest):
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, connect.SanitizeMessage(err.Error()))
	case isStatus(err, http.StatusNotFound):
		connect.WriteError(w, http.StatusNotFound, connect.CodeNotFound, connect.SanitizeMessage(err.Error()))
	case isStatus(err, http.StatusUnauthorized):
		connect.WriteError(w, http.StatusUnauthorized, connect.CodeUnauthenticated, connect.SanitizeMessage(err.Error()))
	default:
		connect.WriteError(w, http.StatusInternalServerError, connect.CodeInternal, connect.SanitizeMessage(err.Error()))
	}
}

func isStatus(err error, status int) bool {
	var apiErr *sandswap.APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

func isRetryable(err error) bool {
	var apiErr *sandswap.APIError
	return errors.As(err, &apiErr) && apiErr.IsRetryable()
}
