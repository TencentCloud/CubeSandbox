// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/gomodule/redigo/redis"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
)

const (
	// routeReadCooldown is how long routing skips Redis after a stall.
	routeReadCooldown = 5 * time.Second
	// routeReadProbeLease covers a granted probe that never reports back.
	routeReadProbeLease = time.Minute
	// routeReadMaxInflight caps reads while the breaker is open.
	routeReadMaxInflight = 16
)

var (
	// routeReadNextProbe is the earliest probe time; 0 means healthy.
	routeReadNextProbe atomic.Int64

	// routeReadInflight counts bounded reads that have not returned yet.
	routeReadInflight atomic.Int32

	// routeReadBound is how long a routing request waits on Redis.
	routeReadBound = 500 * time.Millisecond

	// redisReadFn is a test seam.
	redisReadFn = func(cmd string, args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do(cmd, args...)
	}
)

// RouteReadAllowed reports whether routing may read Redis; after a stall one
// caller per cooldown gets through.
func RouteReadAllowed() bool {
	next := routeReadNextProbe.Load()
	if next == 0 {
		return true
	}
	now := time.Now().UnixNano()
	if now < next {
		return false
	}
	return routeReadNextProbe.CompareAndSwap(next, now+int64(routeReadProbeLease))
}

// RouteReadHealthy reports whether no read has stalled since the last success.
func RouteReadHealthy() bool {
	return routeReadNextProbe.Load() == 0
}

// RouteReadBounded runs read for at most routeReadBound, uncapped while the
// breaker is healthy. False means the result is unusable.
func RouteReadBounded(ctx context.Context, read func()) bool {
	// Cap only an open breaker; a healthy burst must not turn into NotFound.
	if !RouteReadHealthy() && routeReadInflight.Load() >= routeReadMaxInflight {
		releaseProbeLease()
		return false
	}
	routeReadInflight.Add(1)
	done := make(chan bool, 1)
	go func() {
		defer routeReadInflight.Add(-1)
		finished := false
		defer func() { done <- finished }()
		recov.WithRecover(func() {
			read()
			finished = true
		}, func(panicError interface{}) {
			// A panic is an outage, not a single bad entry.
			log.G(ctx).Errorf("route read panic: %v", panicError)
			reportRouteRead(fmt.Errorf("route read panic: %v", panicError))
		})
	}()
	timer := time.NewTimer(routeReadBound)
	defer timer.Stop()
	select {
	case finished := <-done:
		return finished
	case <-timer.C:
		routeReadNextProbe.CompareAndSwap(0, time.Now().Add(routeReadCooldown).UnixNano())
		return false
	}
}

// releaseProbeLease returns an unused probe to the cooldown boundary.
func releaseProbeLease() {
	if next := routeReadNextProbe.Load(); next != 0 {
		routeReadNextProbe.CompareAndSwap(next, time.Now().Add(routeReadCooldown).UnixNano())
	}
}

// reportRouteRead records a Redis read outcome.
func reportRouteRead(err error) {
	if isRouteReadStall(err) {
		routeReadNextProbe.Store(time.Now().Add(routeReadCooldown).UnixNano())
		return
	}
	if routeReadNextProbe.Load() != 0 {
		routeReadNextProbe.Store(0)
	}
}

// isRouteReadStall reports a failure that may block a request: any error except
// a server reply (ErrNil / redis.Error) or errEmptyHostIP.
func isRouteReadStall(err error) bool {
	var serverErr redis.Error
	return err != nil &&
		!errors.Is(err, redis.ErrNil) &&
		!errors.Is(err, errEmptyHostIP) &&
		!errors.As(err, &serverErr)
}
