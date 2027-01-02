// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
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
}

// IdlePolicy is the subset of a committed policy shared with nodes. OnTimeout
// is Master-only (omitted from JSON) so Cubelet stays action-agnostic.
type IdlePolicy struct {
	SandboxID      string `json:"sandbox_id"`
	PolicyID       string `json:"policy_id"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	CreatedAtMs    int64  `json:"-"`
	OnTimeout      string `json:"-"`
	AutoResume     bool   `json:"-"`
	InstanceType   string `json:"-"`
}

// MarshalJSON measures policy age after the batch's route checks and legacy
// upgrades so their latency does not extend the recovered idle window.
func (p IdlePolicy) MarshalJSON() ([]byte, error) {
	type alias IdlePolicy
	out := struct {
		alias
		PolicyAgeMs *int64 `json:"policy_age_ms,omitempty"`
	}{alias: alias(p)}
	if p.CreatedAtMs > 0 {
		age := max(time.Now().UnixMilli()-p.CreatedAtMs, 0)
		out.PolicyAgeMs = &age
	}
	return json.Marshal(out)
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

// NodeIdlePolicies returns committed policies filtered by current published
// ownership. For surviving pre-upgrade running sandboxes whose legacy metadata
// lacks a PolicyID, it performs a one-time lock-guarded upgrade so Cubelet's
// startup bootstrap can arm their timers. IDs skipped due to lock contention
// are returned in retryIDs so bootstrap retries them without blocking the batch.
func NodeIdlePolicies(ctx context.Context, node string, ids []string) ([]IdlePolicy, []string, error) {
	if node == "" || len(ids) == 0 {
		return []IdlePolicy{}, nil, nil
	}
	tp := getTimeoutProvider()
	if tp == nil {
		return nil, nil, errors.New("idle policy service unavailable")
	}
	rows, err := tp.LookupIdlePolicies(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]IdlePolicy, 0, len(rows))
	var missing []string
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		route, err := localcache.ReadPublishedRoute(id)
		if err != nil {
			return nil, nil, err
		}
		if route["HostID"] != node || !hasDialFields(route) {
			continue
		}
		if p, ok := rows[id]; ok {
			out = append(out, p)
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) == 0 {
		return out, nil, nil
	}
	// Distinguish pre-upgrade rows (present in Redis with empty PolicyID) from
	// absent rows before acquiring per-sandbox locks.
	deadlines, err := tp.LookupDeadlines(ctx, missing)
	if err != nil {
		return nil, nil, err
	}
	var retryIDs []string
	for _, id := range missing {
		if !deadlines[id].Found {
			continue
		}
		var upgraded IdlePolicy
		lockErr := sandboxlock.WithLock(ctx, id, sandboxlock.Options{Value: "upgrade-policy", FailFast: true}, func(held context.Context) error {
			var upErr error
			upgraded, upErr = tp.UpgradeIdlePolicy(held, id)
			return upErr
		})
		if lockErr != nil {
			if errors.Is(lockErr, sandboxlock.ErrLockNotAcquired) && ctx.Err() == nil {
				log.G(ctx).Warnf("idle policies: defer contended legacy policy upgrade sandbox=%s node=%s: %v", id, node, lockErr)
				retryIDs = append(retryIDs, id)
				continue
			}
			log.G(ctx).Warnf("idle policies: upgrade legacy policy failed sandbox=%s node=%s: %v", id, node, lockErr)
			return nil, nil, lockErr
		}
		if upgraded.PolicyID != "" {
			out = append(out, upgraded)
		}
	}
	return out, retryIDs, nil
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
