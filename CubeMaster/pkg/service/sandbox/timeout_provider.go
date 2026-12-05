// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
)

// TimeoutProvider is the contract sandbox_timeout.go uses to mutate the
// lifecycle metadata channel without taking a hard build-time dependency on
// pkg/lifecycle. lifecycle.Init() injects a concrete implementation at startup;
type TimeoutProvider interface {
	RefreshTimeout(ctx context.Context, sandboxID string, timeoutSeconds int) (endAtMs int64, err error)
	LookupEndAt(ctx context.Context, sandboxID string) (endAtMs int64, err error)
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

type idlePolicyProvider interface {
	LookupIdlePolicies(context.Context, []string) (map[string]IdlePolicy, error)
}

type idlePolicyMigrator interface {
	MigrationHints(context.Context, []string) (map[string]IdlePolicy, []string, error)
	UpgradeIdlePolicy(context.Context, string) (IdlePolicy, error)
}

func lookupPolicies(ctx context.Context, ids []string) (map[string]IdlePolicy, error) {
	p, ok := getTimeoutProvider().(idlePolicyProvider)
	if !ok {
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

// NodeIdlePolicies filters the bounded metadata batch by current published
// ownership. A revoked route retains HostID, so HostID alone is insufficient.
func NodeIdlePolicies(ctx context.Context, node string, ids []string) ([]IdlePolicy, error) {
	var rows map[string]IdlePolicy
	var err error
	migrator, ok := getTimeoutProvider().(idlePolicyMigrator)
	if ok {
		var legacy []string
		rows, legacy, err = migrator.MigrationHints(ctx, ids)
		if err != nil {
			return nil, err
		}
		// Bound upgrade work independently of normal policy reads. Subsequent
		// pulls can migrate remaining rows without one busy lock blocking all.
		for _, id := range legacy[:min(16, len(legacy))] {
			// Avoid contending on a foreign owner's lock. Recheck after
			// acquisition; neither this prefilter nor the batch is authoritative.
			route, readErr := localcache.ReadPublishedRoute(id)
			if readErr != nil {
				return nil, readErr
			}
			if node == "" || route["HostID"] != node || !hasDialFields(route) {
				continue
			}
			wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			lockErr := sandboxlock.WithLock(wait, id, sandboxlock.Options{Value: "import-policy"}, func(held context.Context) error {
				route, e := localcache.ReadPublishedRoute(id)
				if e != nil || route["HostID"] != node || !hasDialFields(route) {
					return e
				}
				p, e := migrator.UpgradeIdlePolicy(held, id)
				if e == nil && p.PolicyID != "" {
					rows[id] = p
				}
				return e
			})
			cancel()
			if lockErr != nil && !errors.Is(lockErr, sandboxlock.ErrLockNotAcquired) {
				return nil, lockErr
			}
		}
	} else {
		rows, err = lookupPolicies(ctx, ids)
	}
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

type deadlineProvider interface {
	LookupDeadlines(ctx context.Context, sandboxIDs []string) (map[string]DeadlineInfo, error)
}

// LookupSandboxDeadlines returns the live deadline state for the given ids
// when the installed provider supports it. A provider without the extension
// yields nil, which callers treat as unknown.
func LookupSandboxDeadlines(ctx context.Context, sandboxIDs []string) map[string]DeadlineInfo {
	p := getTimeoutProvider()
	if p == nil || len(sandboxIDs) == 0 {
		return nil
	}
	dp, ok := p.(deadlineProvider)
	if !ok {
		return nil
	}
	out, err := dp.LookupDeadlines(ctx, sandboxIDs)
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
