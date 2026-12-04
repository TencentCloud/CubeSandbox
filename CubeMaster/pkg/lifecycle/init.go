// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
)

// Init installs the authoritative idle policy hooks once at startup.
func Init(ctx context.Context) error {
	pool := wrapredis.GetRedis()
	if isNilPool(pool) {
		return errors.New("idle policy Redis pool unavailable")
	}

	store := NewStore(pool)
	setDefaultStore(store)

	sandbox.RegisterAfterCreateSandboxSuccessHook(onAfterCreate)
	// Both the synchronous destroy path (sandbox_remove.callCubelet) and the
	// asynchronous task executor end with their own success hook. Register on
	// both so either deletion path removes its policy.
	sandbox.RegisterAfterDestroySandboxSuccessHook(onAfterDestroy)
	task.RegisterAfterDestroyTaskSuccessHook(onAfterDestroy)
	sandbox.SetTimeoutProvider(&storeTimeoutProvider{store: store})

	log.G(ctx).Infof("lifecycle: idle policy store ready (key=%s)", MetaKey)
	return nil
}

// storeTimeoutProvider adapts our *Store to sandbox.TimeoutProvider.
type storeTimeoutProvider struct {
	store *Store
}

// RefreshTimeout replaces the idle window and its revision, preserving all other policy fields.
func (p *storeTimeoutProvider) RefreshTimeout(ctx context.Context, sandboxID string, timeoutSeconds int) (int64, error) {
	if p == nil || p.store == nil {
		return 0, errors.New("idle policy store unavailable")
	}
	meta, err := p.store.LoadMeta(ctx, sandboxID)
	if err != nil {
		return 0, err
	}
	if meta == nil || meta.SandboxID != sandboxID || (meta.PolicyID == "" && !importablePolicy(sandboxID, meta)) {
		return 0, errors.New("authoritative idle policy not found")
	}
	meta.TimeoutSeconds = &timeoutSeconds
	meta.CreatedAt = time.Now().UnixMilli()
	meta.EndAt = projectedEndAt(meta.CreatedAt, timeoutSeconds)
	if err := p.store.writePolicy(meta); err != nil {
		return 0, err
	}
	return meta.EndAt, nil
}

// CleanupPolicyID distinguishes a completed HDEL from malformed/unavailable
// authority. Batch lookup deliberately omits malformed rows and cannot do so.
func (p *storeTimeoutProvider) CleanupPolicyID(ctx context.Context, id string) (string, error) {
	if p == nil || p.store == nil || p.store.doer == nil || id == "" || ctx.Err() != nil {
		return "", errors.New("idle policy store unavailable")
	}
	v, err := p.store.doer.Do("HGET", MetaKey, id)
	if err != nil || v == nil {
		return "", err
	}
	m, err := decodeLifecycleMeta(v)
	if err != nil || m == nil || m.SandboxID != id || m.PolicyID == "" || m.AutoPause || m.TimeoutSeconds == nil || *m.TimeoutSeconds < 0 {
		return "", errors.New("cannot verify paused cleanup policy")
	}
	return m.PolicyID, nil
}

func (p *storeTimeoutProvider) LookupIdlePolicies(ctx context.Context, ids []string) (map[string]sandbox.IdlePolicy, error) {
	if p == nil || p.store == nil {
		return nil, errors.New("idle policy store unavailable")
	}
	rows, err := p.store.LoadMetas(ctx, ids)
	if err != nil {
		return nil, err
	}
	return idlePolicies(rows), nil
}

func idlePolicies(rows map[string]*SandboxLifecycleMeta) map[string]sandbox.IdlePolicy {
	out := make(map[string]sandbox.IdlePolicy, len(rows))
	for id, m := range rows {
		if m == nil || m.SandboxID != id || m.PolicyID == "" || m.TimeoutSeconds == nil || *m.TimeoutSeconds < -1 {
			continue
		}
		action := "kill"
		if m.AutoPause {
			action = "pause"
		}
		out[id] = sandbox.IdlePolicy{
			SandboxID:      id,
			PolicyID:       m.PolicyID,
			TimeoutSeconds: *m.TimeoutSeconds,
			OnTimeout:      action,
			AutoResume:     m.AutoResume,
			InstanceType:   m.InstanceType,
			CreatedAtMS:    m.CreatedAt,
		}
	}
	return out
}

// Legacy boolean fields used omitempty, so absent means false. Require the
// identifying fields and a self-consistent timing projection from the old writer.
func importablePolicy(id string, m *SandboxLifecycleMeta) bool {
	if m == nil || m.SandboxID != id || m.HostID == "" || m.InstanceType == "" || m.TimeoutSeconds == nil || m.CreatedAt <= 0 || m.PolicyID != "" {
		return false
	}
	t := int64(*m.TimeoutSeconds)
	return (t == -1 && m.EndAt == 0) || (t >= 0 && t <= (math.MaxInt64-m.CreatedAt)/1000 && m.EndAt == m.CreatedAt+t*1000)
}

func (p *storeTimeoutProvider) MigrationHints(ctx context.Context, ids []string) (map[string]sandbox.IdlePolicy, []string, error) {
	rows, err := p.store.LoadMetas(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	var legacy []string
	for id, m := range rows {
		if importablePolicy(id, m) {
			legacy = append(legacy, id)
		}
	}
	return idlePolicies(rows), legacy, nil
}

// UpgradeIdlePolicy is called under the same lock as normal policy writes.
// Never reconstruct a missing/malformed row or reset the legacy deadline.
func (p *storeTimeoutProvider) UpgradeIdlePolicy(ctx context.Context, id string) (sandbox.IdlePolicy, error) {
	m, err := p.store.LoadMeta(ctx, id)
	if err != nil {
		return sandbox.IdlePolicy{}, err
	}
	if importablePolicy(id, m) {
		if err := p.store.writePolicy(m); err != nil {
			return sandbox.IdlePolicy{}, err
		}
	}
	return idlePolicies(map[string]*SandboxLifecycleMeta{id: m})[id], nil
}

// projectedEndAt maps idle TTL to EndAt (unix ms). See docs/guide/lifecycle.md.
func projectedEndAt(nowMs int64, timeoutSeconds int) int64 {
	if timeoutSeconds < 0 {
		return 0
	}
	return nowMs + int64(timeoutSeconds)*1000
}

// LookupEndAt reads the latest deadline from the lifecycle snapshot in Redis.
func (p *storeTimeoutProvider) LookupEndAt(ctx context.Context, sandboxID string) (int64, error) {
	if p == nil || p.store == nil {
		return 0, nil
	}
	meta, err := p.store.LoadMeta(ctx, sandboxID)
	if err != nil {
		return 0, err
	}
	return lifecycleMetaEndAt(meta), nil
}

// LookupDeadlines returns the live deadline plus the timeout mode for each
// sandbox, so callers can distinguish a true never-timeout from a missing or
// unreadable metadata row.
func (p *storeTimeoutProvider) LookupDeadlines(ctx context.Context, sandboxIDs []string) (map[string]sandbox.DeadlineInfo, error) {
	if p == nil || p.store == nil || len(sandboxIDs) == 0 {
		return nil, nil
	}
	metas, err := p.store.LoadMetas(ctx, sandboxIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]sandbox.DeadlineInfo, len(metas))
	for sandboxID, meta := range metas {
		out[sandboxID] = sandbox.DeadlineInfo{
			EndAtMs:        lifecycleMetaEndAt(meta),
			TimeoutSeconds: meta.TimeoutSeconds,
			Found:          true,
		}
	}
	return out, nil
}

func lifecycleMetaEndAt(meta *SandboxLifecycleMeta) int64 {
	if meta == nil {
		return 0
	}
	if meta.EndAt > 0 {
		return meta.EndAt
	}
	if meta.CreatedAt > 0 && meta.TimeoutSeconds != nil && *meta.TimeoutSeconds > 0 {
		return meta.CreatedAt + int64(*meta.TimeoutSeconds)*1000
	}
	return 0
}

// isNilPool guards against wrapredis.GetRedis returning a typed-nil
// (*RedisWrap)(nil) — that satisfies a nil interface check via != nil but
// is functionally unusable. We unwrap by inspecting the concrete pool.
func isNilPool(w *wrapredis.RedisWrap) bool {
	return w == nil || w.RedisConnPool == nil
}

func onAfterCreate(ctx context.Context, sandboxID, hostID, hostIP string, req *sandboxtypes.CreateCubeSandboxReq) error {
	store := getDefaultStore()
	if store == nil || req == nil {
		return sandbox.ErrIdlePolicyWrite
	}
	now := time.Now().UnixMilli()
	// ConstructCubeletReq normalizes req.Timeout before create; guard nil defensively.
	timeoutSeconds := sandboxtypes.NeverTimeout
	if req.Timeout != nil {
		timeoutSeconds = *req.Timeout
	}
	createdAt := now
	endAt := projectedEndAt(createdAt, timeoutSeconds)
	if sandbox.IsEvacuationReplay(ctx) {
		// Evacuation keeps the timeout; only the host changes.
		if existing, err := store.LoadMeta(ctx, sandboxID); err == nil && existing != nil {
			if existing.TimeoutSeconds != nil {
				timeoutSeconds = *existing.TimeoutSeconds
			}
			if existing.CreatedAt > 0 {
				createdAt = existing.CreatedAt
			}
			if existing.EndAt > 0 {
				endAt = existing.EndAt
			}
		}
	}
	ts := timeoutSeconds
	meta := &SandboxLifecycleMeta{
		SandboxID:      sandboxID,
		HostID:         hostID,
		HostIP:         hostIP,
		InstanceType:   req.InstanceType,
		TimeoutSeconds: &ts,
		AutoPause:      req.AutoPause,
		AutoResume:     req.AutoResume,
		CreatedAt:      createdAt,
		EndAt:          endAt,
	}
	if req.Annotations != nil {
		// Template ID is conventionally carried via annotations from CubeAPI;
		// the field is informational so we tolerate it being absent.
		if v, ok := req.Annotations["template_id"]; ok {
			meta.TemplateID = v
		}
	}
	err := sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{Value: "create-policy"}, func(context.Context) error {
		return store.writePolicy(meta)
	})
	if err != nil {
		return fmt.Errorf("%w: %w", sandbox.ErrIdlePolicyWrite, err)
	}
	return nil
}

func onAfterDestroy(_ context.Context, sandboxID string) error {
	return getDefaultStore().deletePolicy(sandboxID)
}
