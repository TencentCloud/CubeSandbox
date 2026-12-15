// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote"
)

const (
	// pullStallTimeoutEnv bounds how long a layer download may go without
	// receiving a single byte. "0" disables the check.
	pullStallTimeoutEnv     = "CUBE_TEMPLATE_CENTER_PULL_STALL_TIMEOUT"
	defaultPullStallTimeout = 2 * time.Minute

	// registryResponseHeaderTimeout bounds the wait for response headers of
	// every registry request (token, manifest, config, blob).
	registryResponseHeaderTimeout = time.Minute
)

var defaultRegistryTransport = newRegistryTransport()

// registryTransport returns a shared clone of go-containerregistry's
// DefaultTransport with a response header timeout. remote still wraps it with
// its retry transport, so a header timeout is retried like any other transient
// error.
func registryTransport() http.RoundTripper {
	return defaultRegistryTransport
}

func newRegistryTransport() *http.Transport {
	base, ok := remote.DefaultTransport.(*http.Transport)
	if !ok {
		base = http.DefaultTransport.(*http.Transport)
	}
	t := base.Clone()
	t.ResponseHeaderTimeout = registryResponseHeaderTimeout
	return t
}

func pullStallTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(pullStallTimeoutEnv))
	if raw == "" {
		return defaultPullStallTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return defaultPullStallTimeout
	}
	return d
}

// stallGuard calls onStall once if touch is not called for timeout. A nil
// guard (timeout <= 0) is valid and does nothing.
type stallGuard struct {
	timeout time.Duration
	timer   *time.Timer
	fired   atomic.Bool
}

func newStallGuard(timeout time.Duration, onStall func()) *stallGuard {
	if timeout <= 0 {
		return nil
	}
	g := &stallGuard{timeout: timeout}
	g.timer = time.AfterFunc(timeout, func() {
		g.fired.Store(true)
		onStall()
	})
	return g
}

func (g *stallGuard) touch() {
	if g != nil {
		g.timer.Reset(g.timeout)
	}
}

func (g *stallGuard) stop() {
	if g != nil {
		g.timer.Stop()
	}
}

func (g *stallGuard) stalled() bool {
	return g != nil && g.fired.Load()
}
