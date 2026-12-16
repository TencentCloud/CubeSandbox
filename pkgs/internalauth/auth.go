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

// reloadInterval throttles file-backed hot-reload reads.
var reloadInterval = 30 * time.Second

type cachedFile struct {
	value string
	ok    bool
	at    time.Time
}

var (
	fileCacheMu sync.RWMutex
	fileCache   = map[string]cachedFile{}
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
	envKeys  []string
	dynamic  bool
	tokens   [][]byte
	warnOnly bool

	mu          sync.RWMutex
	lastReload  time.Time
	lastWarning time.Time
}

// NewVerifier creates a Verifier with explicit tokens and a warning policy.
func NewVerifier(name string, tokens []string, warnOnly bool) *Verifier {
	return &Verifier{
		name:     name,
		tokens:   parseTokens(tokens),
		warnOnly: warnOnly,
	}
}

// FromEnv builds a Verifier for one role, accepting all tokens during rotation.
func FromEnv(envKey string) *Verifier {
	return FromEnvs(envKey)
}

// FromEnvs builds a Verifier accepting tokens from any of the given role env vars.
// When any corresponding *_FILE env var is set, mode and tokens hot-reload from disk.
func FromEnvs(envKeys ...string) *Verifier {
	tokens, warnOnly := loadConfig(envKeys, true, false)
	name := strings.Join(envKeys, "|")
	v := &Verifier{
		name:       name,
		envKeys:    append([]string(nil), envKeys...),
		dynamic:    hasFileSource(envKeys),
		tokens:     tokens,
		warnOnly:   warnOnly,
		lastReload: time.Now(),
	}
	log.Printf("internalauth: [%s] initialized mode=%s configured=%t", name, modeName(warnOnly), len(tokens) > 0)
	return v
}

// TokenFromEnv returns the first non-empty token for outgoing requests.
func TokenFromEnv(envKey string) string {
	for raw := readValue(envKey, true); raw != ""; {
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
	if !ok {
		return false
	}
	tokens, _ := v.current()
	return matchTokens(tokens, tok)
}

// VerifyHeader validates an HTTP/gRPC Authorization header value.
func (v *Verifier) VerifyHeader(authHeader string) Status {
	return v.VerifyCall(authHeader, "", "", "")
}

// VerifyCall includes only the method, query-free path and direct peer in warnings.
func (v *Verifier) VerifyCall(authHeader, method, path, remoteAddr string) Status {
	tokens, warnOnly := v.current()
	if len(tokens) == 0 {
		if warnOnly {
			v.warn("unset; allowing requests in warn mode (set "+EnvAuthMode+"=enforce to require tokens)", method, path, remoteAddr)
			return StatusOK
		}
		v.warn("unset; rejecting requests (fail-closed)", method, path, remoteAddr)
		return StatusNotConfigured
	}
	if tok, ok := extractBearer(authHeader); ok && matchTokens(tokens, tok) {
		return StatusOK
	}
	if warnOnly {
		v.warn("unauthorized request allowed in warn mode", method, path, remoteAddr)
		return StatusOK
	}
	return StatusUnauthorized
}

func (v *Verifier) current() ([][]byte, bool) {
	if !v.dynamic {
		return v.tokens, v.warnOnly
	}
	if reloadInterval > 0 {
		v.mu.RLock()
		if time.Since(v.lastReload) < reloadInterval {
			tokens, warnOnly := v.tokens, v.warnOnly
			v.mu.RUnlock()
			return tokens, warnOnly
		}
		v.mu.RUnlock()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if reloadInterval > 0 && time.Since(v.lastReload) < reloadInterval {
		return v.tokens, v.warnOnly
	}
	tokens, warnOnly := loadConfig(v.envKeys, false, false)
	if warnOnly != v.warnOnly || (len(tokens) > 0) != (len(v.tokens) > 0) {
		log.Printf("internalauth: [%s] reloaded mode=%s configured=%t", v.name, modeName(warnOnly), len(tokens) > 0)
	}
	v.tokens, v.warnOnly, v.lastReload = tokens, warnOnly, time.Now()
	return v.tokens, v.warnOnly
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

func hasFileSource(envKeys []string) bool {
	if strings.TrimSpace(os.Getenv(EnvAuthMode+"_FILE")) != "" {
		return true
	}
	for _, key := range envKeys {
		if strings.TrimSpace(os.Getenv(key+"_FILE")) != "" {
			return true
		}
	}
	return false
}

func loadConfig(envKeys []string, logInvalidMode, useCache bool) ([][]byte, bool) {
	mode := strings.TrimSpace(readValue(EnvAuthMode, useCache))
	warnOnly := mode == "" || strings.EqualFold(mode, "warn")
	if logInvalidMode && !warnOnly && !strings.EqualFold(mode, "enforce") {
		log.Printf("internalauth: unrecognized %s=%q, treating as enforce", EnvAuthMode, mode)
	}
	var raw []string
	for _, key := range envKeys {
		raw = append(raw, strings.Split(readValue(key, useCache), ",")...)
	}
	return parseTokens(raw), warnOnly
}

func readValue(envKey string, useCache bool) string {
	path := strings.TrimSpace(os.Getenv(envKey + "_FILE"))
	if path == "" {
		return os.Getenv(envKey)
	}
	if val, ok := readFileCached(path, useCache); ok {
		return val
	}
	return os.Getenv(envKey)
}

func readFileCached(path string, useCache bool) (string, bool) {
	if useCache && reloadInterval > 0 {
		fileCacheMu.RLock()
		entry, found := fileCache[path]
		fileCacheMu.RUnlock()
		if found && time.Since(entry.at) < reloadInterval {
			return entry.value, entry.ok
		}
	}
	fileCacheMu.Lock()
	defer fileCacheMu.Unlock()
	entry, found := fileCache[path]
	if useCache && found && reloadInterval > 0 && time.Since(entry.at) < reloadInterval {
		return entry.value, entry.ok
	}
	data, err := os.ReadFile(path)
	now := time.Now()
	if err != nil {
		// Preserve last-known value on transient errors; negative-cache missing files.
		fileCache[path] = cachedFile{value: entry.value, ok: entry.ok, at: now}
		return entry.value, entry.ok
	}
	val := strings.TrimSpace(string(data))
	fileCache[path] = cachedFile{value: val, ok: true, at: now}
	return val, true
}

func parseTokens(tokens []string) [][]byte {
	parsed := make([][]byte, 0, len(tokens))
	for _, t := range tokens {
		if s := strings.TrimSpace(t); s != "" {
			parsed = append(parsed, []byte(s))
		}
	}
	return parsed
}

func modeName(warnOnly bool) string {
	if warnOnly {
		return "warn"
	}
	return "enforce"
}

func matchTokens(tokens [][]byte, candidate string) bool {
	cand := []byte(candidate)
	matched := 0
	for _, want := range tokens {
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

// BearerCredentials implements gRPC PerRPCCredentials for a fixed token.
type BearerCredentials string

func (token BearerCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(token)}, nil
}

func (BearerCredentials) RequireTransportSecurity() bool { return false }

// DynamicBearerCredentials reads the active token per RPC for pooled connections.
type DynamicBearerCredentials string

func (envKey DynamicBearerCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if tok := TokenFromEnv(string(envKey)); tok != "" {
		return map[string]string{"authorization": "Bearer " + tok}, nil
	}
	return nil, nil
}

func (DynamicBearerCredentials) RequireTransportSecurity() bool { return false }
