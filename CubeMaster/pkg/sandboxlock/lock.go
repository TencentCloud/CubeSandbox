// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package sandboxlock serializes Master sandbox lifecycle RPCs that must not
// overlap on one sandboxID: pause, resume, delete, and idle policy mutations.
//
// Contract: callers MUST hold the lock until the operation reaches a terminal
// Master outcome (success or recorded failure). Do not return from the
// WithLock callback while leaving CREATING/in-flight work for a background
// goroutine — that would allow resume/delete to interleave. Ignore HTTP/client
// cancel inside the callback (context.WithoutCancel) so disconnect cannot
// unlock mid-op.
//
// Mechanism: SET key NX EX <TTL> with a per-acquire random token; unlock with
// Lua (GET+DEL only when the token still matches). A missed unlock self-heals
// when the TTL expires; a late unlock after expiry cannot delete a newer
// holder's lock. Pause / Resume / Delete use lock TTLs aligned with the
// Pause RPC budget (see PauseTTL / LifecycleTTL). A holder that sets
// Options.KeepAlive renews the TTL while its callback runs, so an operation
// that legitimately outlives the TTL keeps the lock; the TTL then only bounds
// how long a crashed holder blocks others.
package sandboxlock

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
)

const (
	// DefaultTTL covers short lifecycle ops. Unlock is always via defer in
	// WithLock; TTL is only a crash/leak safety net.
	DefaultTTL = 60 * time.Second
	// LifecycleTTL covers Resume/Delete under the unified 120s budget.
	LifecycleTTL = 120 * time.Second
	// PauseTTL covers Cubelet Update(pause): PauseToSnapshot + in-process
	// keep_tombstone Destroy under pauseCubeletRPCTimeout (120s), plus Master Complete.
	PauseTTL = 180 * time.Second
	// AttachTTL bounds a volume attach RPC and any fallback status reconciliation.
	AttachTTL = 210 * time.Second
	// ResumeTTL is an alias of LifecycleTTL for resume callers.
	ResumeTTL = LifecycleTTL
	// DeleteTTL is an alias of LifecycleTTL for delete callers.
	DeleteTTL = LifecycleTTL
	// DefaultRetryInterval is the poll gap while waiting for the lock.
	DefaultRetryInterval = 50 * time.Millisecond

	// unlockScript deletes KEYS[1] only when its value still equals ARGV[1]
	// (this holder's token). Returns 1 if deleted, 0 if ownership was lost.
	unlockScript = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`
	// renewScript resets KEYS[1]'s TTL to ARGV[2] seconds only while its value
	// still equals ARGV[1]. Returns 1 if renewed, 0 if ownership was lost.
	renewScript = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("EXPIRE", KEYS[1], ARGV[2]) else return 0 end`
)

var (
	// ErrLockNotAcquired is returned when the wait budget expires before the lock is held.
	ErrLockNotAcquired = errors.New("sandbox lifecycle lock not acquired")
	// ErrRedisUnavailable is returned when the shared Redis pool cannot be used.
	ErrRedisUnavailable = errors.New("redis unavailable for sandbox lifecycle lock")
	// ErrLockLost is the cause HeldContext reports once a KeepAlive holder
	// no longer holds its lock.
	ErrLockLost = errors.New("sandbox lifecycle lock lost")
)

type doer interface {
	Do(cmd string, args ...interface{}) (interface{}, error)
}

// Options configures WithLock.
type Options struct {
	TTL           time.Duration
	RetryInterval time.Duration
	// FailFast returns ErrLockNotAcquired on the first missed SET NX.
	// Attach uses it so a pause, resume, delete, or other holder is a
	// conflict instead of a wait that can outlast the caller's deadline.
	FailFast bool
	// Value is an optional debug prefix stored with the random lock token
	// (e.g. "pause"). Ownership always uses a per-acquire UUID suffix.
	Value string
	// KeepAlive renews the TTL every TTL/3 while fn runs. Use it only when fn
	// is itself bounded: a callback that never returns then holds the lock
	// for as long as this process lives. fn can watch HeldContext to learn
	// that the lock was lost anyway.
	KeepAlive bool
}

// WithLock waits for the per-sandbox op lock, runs fn, then token-safe unlock.
// Policy writes, Connect, and sandbox lifecycle operations share this lock.
func WithLock(ctx context.Context, sandboxID string, opts Options, fn func(context.Context) error) error {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return errors.New("sandboxID is required")
	}
	if fn == nil {
		return errors.New("nil lock callback")
	}
	if opts.TTL <= 0 {
		opts.TTL = DefaultTTL
	}
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = DefaultRetryInterval
	}
	token := lockToken(opts.Value)

	r := wrapredis.GetRedis()
	if r == nil || r.RedisConnPool == nil {
		return ErrRedisUnavailable
	}
	return withLock(ctx, r, rediskey.LockSandbox(sandboxID), token, opts, fn)
}

func lockToken(debugPrefix string) string {
	id := uuid.NewString()
	if p := strings.TrimSpace(debugPrefix); p != "" {
		return p + ":" + id
	}
	return id
}

func withLock(ctx context.Context, r doer, key, token string, opts Options, fn func(context.Context) error) error {
	if err := acquire(ctx, r, key, token, opts); err != nil {
		return err
	}
	stopRenew := func() {}
	if opts.KeepAlive {
		held, release := context.WithCancelCause(context.Background())
		defer release(nil)
		stopRenew = keepAlive(ctx, r, key, token, opts.TTL, func() { release(ErrLockLost) })
		ctx = context.WithValue(ctx, heldKey{}, held)
	}
	defer func() {
		stopRenew()
		if err := unlock(r, key, token); err != nil {
			log.G(ctx).Warnf("sandboxlock: unlock %s failed: %v", key, err)
		}
	}()
	return fn(ctx)
}

type heldKey struct{}

// HeldContext returns a context that is canceled with ErrLockLost once this
// process can no longer count on the KeepAlive lock whose callback received
// ctx: another holder took it, or two renewals in a row failed (no success
// for TTL - TTL/6), which still leaves TTL/6 before the key can expire. A
// single failed renewal does not cancel it. It carries no values and ignores
// ctx's own cancellation, so it survives context.WithoutCancel(ctx). It is
// nil outside such a callback.
//
// A holder must stop starting work the lock protects once it is done; work
// already in flight is the holder's to finish or roll back.
func HeldContext(ctx context.Context) context.Context {
	held, _ := ctx.Value(heldKey{}).(context.Context)
	return held
}

// HeldContextForTest returns a ctx whose HeldContext is a context already
// canceled with the given cause, standing in for a WithLock callback whose
// KeepAlive lock was lost before the code under test ran. Tests only.
func HeldContextForTest(cause error) context.Context {
	held, release := context.WithCancelCause(context.Background())
	release(cause)
	return context.WithValue(context.Background(), heldKey{}, held)
}

// keepAlive renews key every ttl/3 until the returned stop is called, which
// waits for the renewer to exit. Each successful renewal resets the key's
// expiry to ttl after that renewal was sent. keepAlive calls lost and stops
// renewing when a renewal finds the key no longer ours, or when ttl - ttl/6
// passes after the last successful renewal was sent. Renewals go out ttl/3
// apart, so that deadline falls between the second and third renewal after
// the last success: one failed renewal is retried in time, two in a row give
// the lock up with ttl/6 left before the key may expire and another process
// take it. The deadline runs on its own timer, so a renewal stuck in Redis
// cannot delay it.
//
// The ticker and the first deadline both start when keepAlive is called, just
// after the winning SET returned, so the first cycle keeps the same spacing as
// the rest. That SET started the key's expiry a round trip earlier, which the
// ttl/6 left at the deadline more than covers.
func keepAlive(ctx context.Context, r doer, key, token string, ttl time.Duration, lost func()) (stop func()) {
	ttlSec := int(ttl.Seconds())
	if ttlSec < 1 {
		ttlSec = 1
	}
	margin := ttl - ttl/6
	start := time.Now()
	ticker := time.NewTicker(ttl / 3)
	expired := make(chan struct{})
	lostTimer := time.AfterFunc(time.Until(start.Add(margin)), func() {
		log.G(ctx).Errorf("sandboxlock: no renewal of %s for %s, treating it as lost", key, margin)
		lost()
		close(expired)
	})
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		defer lostTimer.Stop()
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-expired:
				return
			case <-ticker.C:
			}
			sent := time.Now()
			reply, err := r.Do("EVAL", renewScript, 1, key, token, ttlSec)
			if err != nil {
				// The next tick retries; lostTimer decides when to give up.
				log.G(ctx).Warnf("sandboxlock: renew %s failed: %v", key, err)
				continue
			}
			if n, ok := reply.(int64); !ok || n != 1 {
				log.G(ctx).Errorf("sandboxlock: lost %s while still holding it; stop renewing", key)
				lostTimer.Stop()
				lost()
				return
			}
			// Stop reports false once the lock has already been given up.
			if !lostTimer.Stop() {
				return
			}
			lostTimer.Reset(time.Until(sent.Add(margin)))
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-exited
		})
	}
}

func unlock(r doer, key, token string) error {
	_, err := r.Do("EVAL", unlockScript, 1, key, token)
	return err
}

// acquire takes the lock, retrying every opts.RetryInterval until ctx ends
// unless opts.FailFast is set.
func acquire(ctx context.Context, r doer, key, val string, opts Options) error {
	ttlSec := int(opts.TTL.Seconds())
	if ttlSec < 1 {
		ttlSec = 1
	}
	var ticker *time.Ticker
	for {
		reply, err := r.Do("SET", key, val, "NX", "EX", ttlSec)
		if err != nil {
			return fmt.Errorf("sandboxlock SET NX: %w", err)
		}
		if s, ok := reply.(string); ok && s == "OK" {
			return nil
		}
		if opts.FailFast {
			return ErrLockNotAcquired
		}
		if ticker == nil {
			ticker = time.NewTicker(opts.RetryInterval)
			defer ticker.Stop()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %v", ErrLockNotAcquired, ctx.Err())
		case <-ticker.C:
		}
	}
}
