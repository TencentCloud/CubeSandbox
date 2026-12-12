// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package internalauth implements shared bearer-token auth for internal links.
package internalauth

import (
	"context"
	"crypto/subtle"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	EnvNodeToken         = "CUBE_NODE_TOKEN"
	EnvControlPlaneToken = "CUBE_CONTROL_PLANE_TOKEN"

	EnvAuthMode = "CUBE_INTERNAL_AUTH_MODE" // "warn" (default) | "enforce"
)

// Status is the verification outcome for a request.
type Status int

const (
	StatusOK Status = iota
	StatusNotConfigured
	StatusUnauthorized
)

// Verifier checks Authorization Bearer tokens against configured secrets.
type Verifier struct {
	name     string
	tokens   [][]byte
	warnOnly bool

	mu          sync.Mutex
	lastWarning time.Time
}

// NewVerifier creates a Verifier with explicit tokens and a warning policy.
func NewVerifier(name string, tokens []string, warnOnly bool) *Verifier {
	parsed := make([][]byte, 0, len(tokens))
	for _, t := range tokens {
		if s := strings.TrimSpace(t); s != "" {
			parsed = append(parsed, []byte(s))
		}
	}
	return &Verifier{
		name:     name,
		tokens:   parsed,
		warnOnly: warnOnly,
	}
}

// FromEnv builds a Verifier for one role, accepting all tokens during rotation.
func FromEnv(envKey string) *Verifier {
	return FromEnvs(envKey)
}

// FromEnvs builds a Verifier accepting tokens from any of the given role env vars.
func FromEnvs(envKeys ...string) *Verifier {
	mode := strings.TrimSpace(os.Getenv(EnvAuthMode))
	warnOnly := mode == "" || strings.EqualFold(mode, "warn")
	if !warnOnly && !strings.EqualFold(mode, "enforce") {
		log.Printf("internalauth: unrecognized %s=%q, treating as enforce", EnvAuthMode, mode)
	}
	var tokens []string
	for _, key := range envKeys {
		tokens = append(tokens, strings.Split(os.Getenv(key), ",")...)
	}
	name := strings.Join(envKeys, "|")
	v := NewVerifier(name, tokens, warnOnly)
	activeMode := "enforce"
	if warnOnly {
		activeMode = "warn"
	}
	log.Printf("internalauth: [%s] initialized mode=%s configured=%t", name, activeMode, len(v.tokens) > 0)
	return v
}

// TokenFromEnv returns the first non-empty token for outgoing requests.
func TokenFromEnv(envKey string) string {
	for raw := os.Getenv(envKey); raw != ""; {
		token, rest, _ := strings.Cut(raw, ",")
		if token = strings.TrimSpace(token); token != "" {
			return token
		}
		raw = rest
	}
	return ""
}

// MatchesHeader identifies a role by its configured tokens, independent of warn mode.
func (v *Verifier) MatchesHeader(authHeader string) bool {
	tok, ok := extractBearer(authHeader)
	return ok && v.match(tok)
}

// VerifyHeader validates an HTTP/gRPC Authorization header value.
func (v *Verifier) VerifyHeader(authHeader string) Status {
	return v.VerifyCall(authHeader, "", "", "")
}

// VerifyCall includes only the method, query-free path and direct peer in warnings.
func (v *Verifier) VerifyCall(authHeader, method, path, remoteAddr string) Status {
	if len(v.tokens) == 0 {
		if v.warnOnly {
			v.warn("unset; allowing requests in warn mode (set "+EnvAuthMode+"=enforce to require tokens)", method, path, remoteAddr)
			return StatusOK
		}
		v.warn("unset; rejecting requests (fail-closed)", method, path, remoteAddr)
		return StatusNotConfigured
	}
	if v.MatchesHeader(authHeader) {
		return StatusOK
	}
	if v.warnOnly {
		v.warn("unauthorized request allowed in warn mode", method, path, remoteAddr)
		return StatusOK
	}
	return StatusUnauthorized
}

func (v *Verifier) warn(message, method, path, remoteAddr string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if time.Since(v.lastWarning) < time.Minute {
		return
	}
	v.lastWarning = time.Now()
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = host
	}
	log.Printf("internalauth: [%s] %s method=%q path=%q peer=%q", v.name, message, method, path, remoteAddr)
}

func (v *Verifier) match(candidate string) bool {
	cand := []byte(candidate)
	matched := 0
	for _, want := range v.tokens {
		if subtle.ConstantTimeCompare(cand, want) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

func extractBearer(header string) (string, bool) {
	header = strings.TrimSpace(header)
	if len(header) < 7 || !strings.EqualFold(header[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(header[7:])
	return tok, tok != ""
}

// HTTPStatus maps a Status to an HTTP status code and error message.
func HTTPStatus(s Status) (int, string) {
	switch s {
	case StatusNotConfigured:
		return http.StatusServiceUnavailable, "internal auth token is not configured"
	case StatusUnauthorized:
		return http.StatusUnauthorized, "invalid or missing bearer token"
	default:
		return http.StatusOK, ""
	}
}

// SetBearer attaches an Authorization Bearer header when token is non-empty.
func SetBearer(req *http.Request, token string) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// BearerCredentials implements gRPC PerRPCCredentials for Cubelet's internal transport.
type BearerCredentials string

func (token BearerCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(token)}, nil
}

func (BearerCredentials) RequireTransportSecurity() bool { return false }
