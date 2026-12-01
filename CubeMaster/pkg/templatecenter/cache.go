// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

type templateFetchCall struct {
	done chan struct{}
	val  interface{}
	err  error
}

// templateFetchGroup coalesces concurrent in-flight DB reads for the same
// templateID (singleflight) without caching results past the call.
type templateFetchGroup struct {
	mu    sync.Mutex
	calls map[string]*templateFetchCall
}

type templateLockGroup struct {
	locks sync.Map
}

var (
	templateRequestFetchGroup = &templateFetchGroup{calls: make(map[string]*templateFetchCall)}
	templateRequestLockGroup  = &templateLockGroup{}
)

func (g *templateLockGroup) get(templateID string) *sync.RWMutex {
	if templateID == "" {
		return nil
	}
	if v, ok := g.locks.Load(templateID); ok {
		lock, _ := v.(*sync.RWMutex)
		if lock != nil {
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
