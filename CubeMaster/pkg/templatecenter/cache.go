// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gomodule/redigo/redis"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

const defaultTemplateRedisCacheTTL = time.Hour

var errTemplateRedisUnavailable = errors.New("template redis cache unavailable")

type templateFetchCall struct {
	done chan struct{}
	val  interface{}
	err  error
}

// templateFetchGroup coalesces concurrent in-flight DB reads for the same
// templateID (singleflight) without retaining process-local cache entries.
type templateFetchGroup struct {
	mu    sync.Mutex
	calls map[string]*templateFetchCall
}

type templateLockGroup struct {
	locks sync.Map
}

type cachedResolvedTemplate struct {
	Req  *sandboxtypes.CreateCubeSandboxReq `json:"req"`
	Kind string                             `json:"kind"`
}

type readyReplicaEntry struct {
	NodeID string `json:"node_id"`
	NodeIP string `json:"node_ip"`
}

var (
	templateRequestFetchGroup  = &templateFetchGroup{calls: make(map[string]*templateFetchCall)}
	templateLocalityFetchGroup = &templateFetchGroup{calls: make(map[string]*templateFetchCall)}
	templateRequestLockGroup   = &templateLockGroup{}
	templateRedisDoFn          = defaultTemplateRedisDo
)

func (g *templateLockGroup) get(templateID string) *sync.RWMutex {
	if templateID == "" {
		return nil
	}
	if v, ok := g.locks.Load(templateID); ok {
		if lock, _ := v.(*sync.RWMutex); lock != nil {
			return lock
		}
	}
	lock := &sync.RWMutex{}
	actual, _ := g.locks.LoadOrStore(templateID, lock)
	lock, _ = actual.(*sync.RWMutex)
	return lock
}

func withTemplateReadLock(templateID string, fn func() error) error {
	lock := templateRequestLockGroup.get(templateID)
	if lock == nil {
		return fn()
	}
	lock.RLock()
	defer lock.RUnlock()
	return fn()
}

func withTemplateWriteLock(templateID string, fn func() error) error {
	lock := templateRequestLockGroup.get(templateID)
	if lock == nil {
		return fn()
	}
	lock.Lock()
	defer lock.Unlock()
	return fn()
}

func (g *templateFetchGroup) Do(ctx context.Context, key string, fn func() (interface{}, error)) (interface{}, error) {
	g.mu.Lock()
	if call, ok := g.calls[key]; ok {
		g.mu.Unlock()
		_, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateWait,
			trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, key)))
		<-call.done
		span.End()
		return call.val, call.err
	}
	call := &templateFetchCall{done: make(chan struct{})}
	g.calls[key] = call
	g.mu.Unlock()

	call.val, call.err = fn()
	close(call.done)

	g.mu.Lock()
	delete(g.calls, key)
	g.mu.Unlock()
	return call.val, call.err
}

func defaultTemplateRedisDo(cmd string, args ...interface{}) (interface{}, error) {
	cfg := config.GetConfig()
	if cfg == nil || cfg.RedisConf == nil {
		return nil, errTemplateRedisUnavailable
	}
	rc := cfg.RedisConf
	if strings.TrimSpace(rc.Nodes) == "" && strings.TrimSpace(rc.ClusterNodes) == "" && strings.TrimSpace(rc.SentinelNodes) == "" {
		return nil, errTemplateRedisUnavailable
	}
	client := wrapredis.GetRedis()
	if client == nil {
		return nil, errTemplateRedisUnavailable
	}
	return client.Do(cmd, args...)
}

func templateRedisCacheTTLSeconds() int64 {
	ttl := defaultTemplateRedisCacheTTL
	if cfg := config.GetConfig(); cfg != nil && cfg.Common != nil && cfg.Common.TemplateCacheTTL > 0 {
		ttl = cfg.Common.TemplateCacheTTL
	}
	sec := int64(ttl / time.Second)
	if sec < 1 {
		return 1
	}
	return sec
}

func getRedisJSON(key string, dst interface{}) bool {
	raw, err := redis.Bytes(templateRedisDoFn("GET", key))
	if err != nil || len(raw) == 0 {
		return false
	}
	return json.Unmarshal(raw, dst) == nil
}

func setRedisJSON(key string, val interface{}) {
	raw, err := json.Marshal(val)
	if err != nil {
		return
	}
	_, _ = templateRedisDoFn("SET", key, raw, "EX", templateRedisCacheTTLSeconds())
}

func deleteRedisKey(key string) {
	if _, err := templateRedisDoFn("DEL", key); err != nil && !errors.Is(err, errTemplateRedisUnavailable) {
		log.G(context.Background()).Warnf("delete template redis cache key=%s failed: %v", key, err)
	}
}

func getRedisResolvedTemplate(templateID string) (resolvedTemplateRecord, bool) {
	if templateID == "" {
		return resolvedTemplateRecord{}, false
	}
	var cached cachedResolvedTemplate
	if !getRedisJSON(rediskey.TemplateResolved(templateID), &cached) || cached.Req == nil {
		return resolvedTemplateRecord{}, false
	}
	return resolvedTemplateRecord{req: cached.Req, kind: cached.Kind}, true
}

func setRedisResolvedTemplate(templateID string, rec resolvedTemplateRecord) {
	if templateID == "" || rec.req == nil {
		return
	}
	setRedisJSON(rediskey.TemplateResolved(templateID), cachedResolvedTemplate{
		Req:  rec.req,
		Kind: rec.kind,
	})
}

func getRedisReadyReplicas(templateID string) ([]readyReplicaEntry, bool) {
	if templateID == "" {
		return nil, false
	}
	var entries []readyReplicaEntry
	if !getRedisJSON(rediskey.TemplateReadyReplicas(templateID), &entries) {
		return nil, false
	}
	return entries, true
}

func setRedisReadyReplicas(templateID string, entries []readyReplicaEntry) {
	if templateID == "" {
		return
	}
	if entries == nil {
		entries = []readyReplicaEntry{}
	}
	setRedisJSON(rediskey.TemplateReadyReplicas(templateID), entries)
}

func invalidateTemplateResolvedCache(templateID string) {
	if templateID = strings.TrimSpace(templateID); templateID != "" {
		deleteRedisKey(rediskey.TemplateResolved(templateID))
	}
}

func invalidateTemplateReadyReplicasCache(templateID string) {
	if templateID = strings.TrimSpace(templateID); templateID != "" {
		deleteRedisKey(rediskey.TemplateReadyReplicas(templateID))
	}
}

func invalidateTemplateRedisCaches(templateID string) {
	invalidateTemplateResolvedCache(templateID)
	invalidateTemplateReadyReplicasCache(templateID)
}

func registerReadyTemplateReplicas(templateID string, replicas []ReplicaStatus) {
	for _, replica := range replicas {
		if !isReplicaSchedulable(replica) || replica.NodeID == "" {
			continue
		}
		localcache.RegisterTemplateReplica(templateID, replica.NodeID, 1)
	}
}

func reportTemplateMetric(ctx context.Context, callee, endpoint, calleeAction string, cost time.Duration, code int64) {
	log.ReportExt(ctx, callee, endpoint, "Create", calleeAction, cost, code)
}

func ReportResolveMetric(ctx context.Context, cost time.Duration) {
	reportTemplateMetric(ctx, constants.CubeMasterTemplateID, constants.CubeMasterTemplateID, constants.ActionTemplateResolve, cost, 0)
}

// ReportResolveStageMetric emits a per-stage trace for the sub-phases of
// dealCubeboxCreateReqWithTemplateCenter (request / locality / bind).
func ReportResolveStageMetric(ctx context.Context, action string, cost time.Duration) {
	reportTemplateMetric(ctx, constants.CubeMasterTemplateID, constants.CubeMasterTemplateID, action, cost, 0)
}
