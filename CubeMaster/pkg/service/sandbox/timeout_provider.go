// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

// TimeoutProvider is the single contract between the sandbox package and the
// lifecycle policy store (pkg/lifecycle). lifecycle.Init() installs the
// concrete implementation once at startup.
type TimeoutProvider interface {
	RefreshTimeout(ctx context.Context, sandboxID string, timeoutSeconds int) (endAtMs int64, err error)
	LookupEndAt(ctx context.Context, sandboxID string) (endAtMs int64, err error)
	LookupDeadlines(ctx context.Context, sandboxIDs []string) (map[string]DeadlineInfo, error)
	LookupIdlePolicies(ctx context.Context, sandboxIDs []string) (map[string]IdlePolicy, error)
	UpgradeIdlePolicy(ctx context.Context, sandboxID string) (IdlePolicy, error)
	CleanupPolicyID(ctx context.Context, sandboxID string) (string, error)
}

// IdlePolicy is the subset of a committed policy a node can execute.
type IdlePolicy struct {
	SandboxID      string `json:"sandbox_id"`
	PolicyID       string `json:"policy_id"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	OnTimeout      string `json:"on_timeout"`
	AutoResume     bool   `json:"-"`
	InstanceType   string `json:"-"`
	CreatedAtMS    int64  `json:"-"`
}

func lookupPolicies(ctx context.Context, ids []string) (map[string]IdlePolicy, error) {
	p := getTimeoutProvider()
	if p == nil {
		return nil, errors.New("idle policy service unavailable")
	}
	return p.LookupIdlePolicies(ctx, ids)
}

func hasDialFields(route map[string]string) bool {
	if route["SandboxIP"] != "" {
		return true
	}
	for k, v := range route {
		if port, err := strconv.ParseUint(k, 10, 16); err == nil && port != 0 && v != "" {
			return true
		}
	}
	return false
}

// NodeIdlePolicies is a pure read: it returns committed policies filtered by
// current published ownership. Legacy policy upgrades happen on explicit
// set_timeout or wake/connect rather than mutating inside a read path.
func NodeIdlePolicies(ctx context.Context, node string, ids []string) ([]IdlePolicy, error) {
	rows, err := lookupPolicies(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]IdlePolicy, 0, len(rows))
	for id, p := range rows {
		route, err := localcache.ReadPublishedRoute(id)
		if err != nil {
			return nil, err
		}
		if node != "" && route["HostID"] == node && hasDialFields(route) {
			out = append(out, p)
		}
	}
	return out, nil
}

// DeadlineInfo is the live timeout state of one sandbox, read from the
// lifecycle metadata (the same source queries use), not from the create-time
// spec: a later set-timeout changes only the metadata.
type DeadlineInfo struct {
	EndAtMs        int64
	TimeoutSeconds *int
	// Found is false when no metadata row exists, which is "unknown", not
	// "never".
	Found bool
}

// LookupSandboxDeadlines returns the live deadline state for the given ids.
func LookupSandboxDeadlines(ctx context.Context, sandboxIDs []string) map[string]DeadlineInfo {
	p := getTimeoutProvider()
	if p == nil || len(sandboxIDs) == 0 {
		return nil
	}
	out, err := p.LookupDeadlines(ctx, sandboxIDs)
	if err != nil {
		log.G(ctx).Warnf("lookup deadline batch failed: %v", err)
		return nil
	}
	return out
}

var (
	timeoutProviderMu sync.RWMutex
	timeoutProvider   TimeoutProvider
)

// SetTimeoutProvider installs the singleton implementation. lifecycle.Init
// calls it exactly once during process startup.
func SetTimeoutProvider(p TimeoutProvider) {
	timeoutProviderMu.Lock()
	timeoutProvider = p
	timeoutProviderMu.Unlock()
}

func getTimeoutProvider() TimeoutProvider {
	timeoutProviderMu.RLock()
	defer timeoutProviderMu.RUnlock()
	return timeoutProvider
}

// LookupSandboxEndAt is a thin convenience wrapper around the installed
// TimeoutProvider's LookupEndAt.
func LookupSandboxEndAt(ctx context.Context, sandboxID string) int64 {
	p := getTimeoutProvider()
	if p == nil || sandboxID == "" {
		return 0
	}
	endAt, err := p.LookupEndAt(ctx, sandboxID)
	if err != nil {
		return 0
	}
	return endAt
}
