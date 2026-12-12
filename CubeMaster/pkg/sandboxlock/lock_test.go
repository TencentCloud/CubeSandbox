// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxlock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeRedis struct {
	mu              sync.Mutex
	store           map[string]string
	expiresAt       map[string]time.Time
	renewCalls      int
	renewErr        error
	renewFailOnCall int // 1-indexed renewCalls value that fails once; 0 = disabled.
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{store: map[string]string{}, expiresAt: map[string]time.Time{}}
}

// expireLocked drops key if its EX has passed, mirroring real Redis lazy
// expiry on access. Callers must hold f.mu.
func (f *fakeRedis) expireLocked(key string) {
	if exp, ok := f.expiresAt[key]; ok && time.Now().After(exp) {
		delete(f.store, key)
		delete(f.expiresAt, key)
	}
}

func (f *fakeRedis) Do(cmd string, args ...interface{}) (interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch cmd {
	case "SET":
		key := args[0].(string)
		val := args[1].(string)
		f.expireLocked(key)
		nx := false
		ttlSec := -1
		for i, a := range args[2:] {
			if s, ok := a.(string); ok && s == "NX" {
				nx = true
			}
			if s, ok := a.(string); ok && s == "EX" && i+1 < len(args[2:]) {
				if n, ok := args[2:][i+1].(int); ok {
					ttlSec = n
				}
			}
		}
		if nx {
			if _, ok := f.store[key]; ok {
				return nil, nil
			}
		}
		f.store[key] = val
		if ttlSec >= 0 {
			f.expiresAt[key] = time.Now().Add(time.Duration(ttlSec) * time.Second)
		} else {
			delete(f.expiresAt, key)
		}
		return "OK", nil
	case "EVAL":
		// EVAL script numkeys key token [ttlSec]
		if len(args) < 4 {
			return nil, errors.New("EVAL needs script, numkeys, key, token")
		}
		script := args[0].(string)
		key := args[2].(string)
		token := args[3].(string)
		f.expireLocked(key)
		switch script {
		case renewScript:
			f.renewCalls++
			if f.renewErr != nil {
				return nil, f.renewErr
			}
			if f.renewFailOnCall != 0 && f.renewCalls == f.renewFailOnCall {
				return nil, errors.New("simulated transient renew failure")
			}
			if f.store[key] != token {
				return int64(0), nil
			}
			ttlSec := args[4].(int)
			f.expiresAt[key] = time.Now().Add(time.Duration(ttlSec) * time.Second)
			return int64(1), nil
		case unlockScript:
			if f.store[key] == token {
				delete(f.store, key)
				delete(f.expiresAt, key)
				return int64(1), nil
			}
			return int64(0), nil
		default:
			return nil, errors.New("unexpected EVAL script")
		}
	case "DEL":
		return nil, errors.New("sandboxlock must unlock via EVAL, not DEL")
	default:
		return nil, errors.New("unexpected cmd " + cmd)
	}
}

func (f *fakeRedis) renewCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewCalls
}

func (f *fakeRedis) setToken(key, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.store[key] = token
}

// forceExpire simulates the TTL having passed without a real sleep: acquire()
// rounds any TTL under a second up to a 1-second EX, so waiting out a real
// TTL in a fast unit test is impractical.
func (f *fakeRedis) forceExpire(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expiresAt[key] = time.Now().Add(-time.Second)
}

// setRenewErr makes every subsequent renewScript EVAL fail with err (nil
// clears it), simulating a Redis outage that reaches this holder but not a
// competing one.
func (f *fakeRedis) setRenewErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewErr = err
}

// setRenewFailOnCall makes exactly the n-th renewScript EVAL (1-indexed, by
// call order) fail with a transient error; every other call succeeds
// normally. 0 disables it.
func (f *fakeRedis) setRenewFailOnCall(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewFailOnCall = n
}

func TestWithLockSerializes(t *testing.T) {
	r := newFakeRedis()
	ctx := context.Background()
	var order []int
	var mu sync.Mutex
	started := make(chan struct{})
	releaseFirst := make(chan struct{})

	errCh := make(chan error, 2)
	go func() {
		errCh <- withLock(ctx, r, "k", "a", Options{TTL: 10 * time.Second, RetryInterval: 10 * time.Millisecond}, func(context.Context) error {
			close(started)
			<-releaseFirst
			mu.Lock()
			order = append(order, 1)
			mu.Unlock()
			return nil
		})
	}()
	<-started
	go func() {
		errCh <- withLock(ctx, r, "k", "b", Options{TTL: 10 * time.Second, RetryInterval: 10 * time.Millisecond}, func(context.Context) error {
			mu.Lock()
			order = append(order, 2)
			mu.Unlock()
			return nil
		})
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseFirst)
	if err := <-errCh; err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("second lock: %v", err)
	}
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("order=%v want [1 2]", order)
	}
}

func TestWithLockFailFastDoesNotWait(t *testing.T) {
	r := newFakeRedis()
	r.store["k"] = "pause"
	start := time.Now()
	err := withLock(context.Background(), r, "k", "attach", Options{TTL: 10 * time.Second, FailFast: true}, func(context.Context) error {
		t.Fatal("fn should not run")
		return nil
	})
	if !errors.Is(err, ErrLockNotAcquired) {
		t.Fatalf("err=%v want ErrLockNotAcquired", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("fail-fast waited %s", time.Since(start))
	}
}

func TestWithLockContextCancel(t *testing.T) {
	r := newFakeRedis()
	r.store["k"] = "held"
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := withLock(ctx, r, "k", "waiter", Options{TTL: 10 * time.Second, RetryInterval: 10 * time.Millisecond}, func(context.Context) error {
		t.Fatal("fn should not run")
		return nil
	})
	if !errors.Is(err, ErrLockNotAcquired) {
		t.Fatalf("err=%v want ErrLockNotAcquired", err)
	}
}

func TestUnlockDoesNotDeleteForeignToken(t *testing.T) {
	r := newFakeRedis()
	r.store["k"] = "holder-b"
	if err := unlock(r, "k", "holder-a"); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if got := r.store["k"]; got != "holder-b" {
		t.Fatalf("store=%q want holder-b (stale unlock must not steal lock)", got)
	}
}

func TestUnlockDeletesOwnToken(t *testing.T) {
	r := newFakeRedis()
	r.store["k"] = "holder-a"
	if err := unlock(r, "k", "holder-a"); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, ok := r.store["k"]; ok {
		t.Fatal("expected key deleted")
	}
}

func TestDefaultTTLIs60s(t *testing.T) {
	if DefaultTTL != 60*time.Second {
		t.Fatalf("DefaultTTL=%v want 60s", DefaultTTL)
	}
}

func TestLockTokenIncludesDebugPrefix(t *testing.T) {
	tok := lockToken("pause")
	if len(tok) < len("pause:")+10 || tok[:6] != "pause:" {
		t.Fatalf("token=%q want pause:<uuid>", tok)
	}
}

// TestKeepAliveRenewsPastOriginalTTL: with KeepAlive, a callback that runs
// longer than TTL keeps the lock -- a competing FailFast acquire must still
// fail after the original TTL would have expired, and must succeed only
// once the holder actually unlocks.
func TestKeepAliveRenewsPastOriginalTTL(t *testing.T) {
	r := newFakeRedis()
	ctx := context.Background()
	ttl := 120 * time.Millisecond
	started := make(chan struct{})
	proceed := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(ctx, r, "k", "holder", Options{TTL: ttl, RetryInterval: 10 * time.Millisecond, KeepAlive: true}, func(context.Context) error {
			close(started)
			<-proceed
			return nil
		})
	}()
	<-started

	// Outlive the original TTL by more than one keepAlive tick (ttl/3).
	time.Sleep(ttl + ttl/2)
	if err := withLock(ctx, r, "k", "competitor", Options{TTL: ttl, FailFast: true}, func(context.Context) error {
		t.Fatal("competitor must not acquire while the holder's KeepAlive renews the TTL")
		return nil
	}); !errors.Is(err, ErrLockNotAcquired) {
		t.Fatalf("competitor err=%v want ErrLockNotAcquired", err)
	}
	if got := r.renewCount(); got == 0 {
		t.Fatal("expected at least one renew EVAL call while fn was still running")
	}

	close(proceed)
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
	if err := withLock(ctx, r, "k", "next-holder", Options{TTL: ttl, FailFast: true}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("lock must be free once the holder released it: %v", err)
	}
}

// TestNoKeepAliveLetsTTLExpireUnderLongRunningFn: without KeepAlive, a
// callback that outlives TTL leaves the lock to expire naturally, so another
// acquirer can take it over mid-callback -- the opposite of KeepAlive.
func TestNoKeepAliveLetsTTLExpireUnderLongRunningFn(t *testing.T) {
	r := newFakeRedis()
	ctx := context.Background()
	ttl := 40 * time.Millisecond
	started := make(chan struct{})
	proceed := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(ctx, r, "k", "holder", Options{TTL: ttl, RetryInterval: 10 * time.Millisecond}, func(context.Context) error {
			close(started)
			<-proceed
			return nil
		})
	}()
	<-started

	// acquire() rounds the sub-second TTL up to a 1-second Redis EX, so
	// simulate it having actually expired instead of sleeping a real second.
	r.forceExpire("k")
	if err := withLock(ctx, r, "k", "competitor", Options{TTL: ttl, FailFast: true}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("competitor should acquire once the un-renewed TTL expires: %v", err)
	}
	close(proceed)
	<-errCh // the original holder's stale unlock is a token-mismatch no-op.
	if got := r.renewCount(); got != 0 {
		t.Fatalf("renewCalls=%d want 0 without KeepAlive", got)
	}
}

// TestKeepAliveStopsRenewingAfterUnlock: stop() (called from WithLock's defer
// before unlock) must wait for the renewer goroutine to exit, so no renew
// call can race a later holder's own acquire/renew cycle.
func TestKeepAliveStopsRenewingAfterUnlock(t *testing.T) {
	r := newFakeRedis()
	ctx := context.Background()
	ttl := 30 * time.Millisecond
	if err := withLock(ctx, r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("withLock: %v", err)
	}
	after := r.renewCount()
	time.Sleep(ttl * 3)
	if got := r.renewCount(); got != after {
		t.Fatalf("renewCalls grew from %d to %d after WithLock returned; stop() must wait for the renewer to exit", after, got)
	}
}

// TestKeepAliveStopsOnceTokenReplaced: if the key's value no longer matches
// this holder's token (lost ownership -- e.g. a stale instance resurfacing,
// or manual intervention), the renewer must stop trying and must never
// resurrect or extend a different holder's entry.
func TestKeepAliveStopsOnceTokenReplaced(t *testing.T) {
	r := newFakeRedis()
	ctx := context.Background()
	ttl := 30 * time.Millisecond
	started := make(chan struct{})
	proceed := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(ctx, r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(context.Context) error {
			close(started)
			<-proceed
			return nil
		})
	}()
	<-started
	time.Sleep(ttl) // let at least one renew tick fire while we still own it.
	r.setToken("k", "someone-else")

	close(proceed)
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
	// The stale unlock (token mismatch) must not touch the new holder's entry.
	if got := r.store["k"]; got != "someone-else" {
		t.Fatalf("store[k]=%q, want someone-else's token left untouched", got)
	}
}

// TestHeldContextNilWithoutKeepAlive: HeldContext is only meaningful inside a
// KeepAlive callback; without KeepAlive it must be nil, not a context that
// happens to never cancel.
func TestHeldContextNilWithoutKeepAlive(t *testing.T) {
	r := newFakeRedis()
	var held context.Context
	if err := withLock(context.Background(), r, "k", "holder", Options{TTL: 10 * time.Second}, func(ctx context.Context) error {
		held = HeldContext(ctx)
		return nil
	}); err != nil {
		t.Fatalf("withLock: %v", err)
	}
	if held != nil {
		t.Fatalf("HeldContext=%v, want nil without KeepAlive", held)
	}
}

// TestHeldContextCanceledWhenTokenReplaced: once the key's value no longer
// matches this holder's token, HeldContext must cancel with ErrLockLost so
// the callback can stop starting new protected work -- and it must still be
// observable after context.WithoutCancel, since Update derives its working
// ctx that way before running the resume.
func TestHeldContextCanceledWhenTokenReplaced(t *testing.T) {
	r := newFakeRedis()
	ttl := 30 * time.Millisecond
	started := make(chan struct{})
	var held context.Context
	var heldAfterWithoutCancel context.Context
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(context.Background(), r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(ctx context.Context) error {
			held = HeldContext(ctx)
			heldAfterWithoutCancel = HeldContext(context.WithoutCancel(ctx))
			close(started)
			<-held.Done()
			return nil
		})
	}()
	<-started
	if held == nil {
		t.Fatal("HeldContext must be non-nil inside a KeepAlive callback")
	}
	select {
	case <-held.Done():
		t.Fatal("HeldContext must not be canceled while the token still matches")
	default:
	}
	time.Sleep(ttl) // let at least one renew tick fire while we still own it.
	r.setToken("k", "someone-else")

	select {
	case <-held.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("HeldContext was never canceled after the token was replaced")
	}
	if cause := context.Cause(held); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("context.Cause(held)=%v, want ErrLockLost", cause)
	}
	if heldAfterWithoutCancel != held {
		t.Fatalf("HeldContext must return the same context through context.WithoutCancel")
	}
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
}

// TestHeldContextCanceledAfterRenewFailuresPersistForAWholeTTL: transient
// renew errors (the next tick retries) must not cancel HeldContext, but once
// no renewal has succeeded for a whole TTL, HeldContext must cancel --
// another process may already hold the lock by then.
func TestHeldContextCanceledAfterRenewFailuresPersistForAWholeTTL(t *testing.T) {
	r := newFakeRedis()
	ttl := 60 * time.Millisecond
	started := make(chan struct{})
	var held context.Context
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(context.Background(), r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(ctx context.Context) error {
			held = HeldContext(ctx)
			close(started)
			<-held.Done()
			return nil
		})
	}()
	<-started

	r.setRenewErr(errors.New("redis unreachable"))
	// Under one TTL of failures: must still be alive (transient misses retry).
	time.Sleep(ttl / 2)
	select {
	case <-held.Done():
		t.Fatal("HeldContext must not cancel on a transient renew failure under one TTL")
	default:
	}

	select {
	case <-held.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("HeldContext was never canceled after renewals failed for a whole TTL")
	}
	if cause := context.Cause(held); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("context.Cause(held)=%v, want ErrLockLost", cause)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
}

// TestHeldContextNotCanceledWhileRenewalsSucceed: the common case -- as long
// as renewals keep succeeding, HeldContext must stay alive for as long as
// the callback runs.
func TestHeldContextNotCanceledWhileRenewalsSucceed(t *testing.T) {
	r := newFakeRedis()
	ttl := 30 * time.Millisecond
	started := make(chan struct{})
	proceed := make(chan struct{})
	var held context.Context
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(context.Background(), r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(ctx context.Context) error {
			held = HeldContext(ctx)
			close(started)
			<-proceed
			return nil
		})
	}()
	<-started

	time.Sleep(ttl * 4) // several renew ticks' worth, well past the original TTL.
	select {
	case <-held.Done():
		t.Fatalf("HeldContext canceled while renewals keep succeeding: %v", context.Cause(held))
	default:
	}
	close(proceed)
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
}

// TestHeldContextNotCanceledByASingleTransientRenewFailure: a single failed
// renewal -- whether it is the very first one or one in the middle of a long
// run -- is always retried at the next tick (ttl/3 later), well before the
// ttl-ttl/6 deadline, and must never cancel HeldContext. Each case runs 20
// times to make sure it is stable, not just lucky once.
func TestHeldContextNotCanceledByASingleTransientRenewFailure(t *testing.T) {
	// Renewals go out every ttl/3 and the lock is given up ttl - ttl/6 after
	// the last success, so the retry after one failure has ttl/6 of slack.
	// A longer ttl keeps that slack comfortable for the timers below.
	ttl := 600 * time.Millisecond
	cases := []struct {
		name string
		n    int
	}{
		{"first_renewal_fails", 1},
		{"a_middle_renewal_fails", 3},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// 20 independent holders, run in parallel, each with its own fake.
			for i := 0; i < 20; i++ {
				i := i
				t.Run(fmt.Sprintf("iter%02d", i), func(t *testing.T) {
					t.Parallel()
					r := newFakeRedis()
					r.setRenewFailOnCall(tc.n)
					started := make(chan context.Context, 1)
					proceed := make(chan struct{})
					errCh := make(chan error, 1)
					go func() {
						errCh <- withLock(context.Background(), r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(ctx context.Context) error {
							started <- HeldContext(ctx)
							<-proceed
							return nil
						})
					}()
					held := <-started

					// Several renewals past the failed one, well beyond any
					// single-failure deadline.
					time.Sleep(ttl * 3)
					select {
					case <-held.Done():
						t.Fatalf("iter %d: HeldContext canceled by a single transient renew failure (call #%d): %v", i, tc.n, context.Cause(held))
					default:
					}
					close(proceed)
					if err := <-errCh; err != nil {
						t.Fatalf("iter %d: holder: %v", i, err)
					}
				})
			}
		})
	}
}

// slowRenewRedis wraps fakeRedis to delay every renewScript EVAL by delay,
// simulating a renewal call stuck in Redis, without holding fakeRedis's own
// mutex while sleeping (the sleep happens before Do is entered).
type slowRenewRedis struct {
	*fakeRedis
	delay time.Duration
}

func (s *slowRenewRedis) Do(cmd string, args ...interface{}) (interface{}, error) {
	if cmd == "EVAL" {
		if script, ok := args[0].(string); ok && script == renewScript {
			time.Sleep(s.delay)
		}
	}
	return s.fakeRedis.Do(cmd, args...)
}

// TestHeldContextCanceledBeforeAFullTTLWhenRenewalsFailFromTheStart: once two
// renewals in a row have failed, only ttl/6 is left before the key may
// expire, so HeldContext must cancel at ~ttl-ttl/6 (~5/6 ttl, after the
// second failed tick) -- clearly before a whole ttl has passed.
func TestHeldContextCanceledBeforeAFullTTLWhenRenewalsFailFromTheStart(t *testing.T) {
	r := newFakeRedis()
	ttl := 300 * time.Millisecond
	margin := ttl - ttl/6 // 250ms
	r.setRenewErr(errors.New("redis unreachable"))
	started := make(chan struct{})
	var held context.Context
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(context.Background(), r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(ctx context.Context) error {
			held = HeldContext(ctx)
			close(started)
			<-held.Done()
			return nil
		})
	}()
	start := time.Now()
	<-started

	select {
	case <-held.Done():
		t.Fatalf("HeldContext canceled too early at %v, want >= ~%v (ttl-ttl/6)", time.Since(start), margin)
	case <-time.After(time.Duration(float64(ttl) * 0.55)): // well under margin (~0.83*ttl).
	}

	select {
	case <-held.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("HeldContext was never canceled after renewals failed from the start")
	}
	if elapsed := time.Since(start); elapsed >= ttl {
		t.Fatalf("HeldContext canceled at %v, want strictly before a whole ttl (%v)", elapsed, ttl)
	}
	if cause := context.Cause(held); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("context.Cause(held)=%v, want ErrLockLost", cause)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
}

// TestHeldContextCanceledAtMarginEvenWhileARenewalIsBlocked: the cancellation
// deadline runs on its own timer, armed from when the renewal was *sent*, so
// a renewal stuck in Redis past that deadline must not delay the
// cancellation.
func TestHeldContextCanceledAtMarginEvenWhileARenewalIsBlocked(t *testing.T) {
	ttl := 300 * time.Millisecond
	margin := ttl - ttl/6 // 250ms
	r := &slowRenewRedis{fakeRedis: newFakeRedis(), delay: margin + 40*time.Millisecond}
	started := make(chan struct{})
	var held context.Context
	errCh := make(chan error, 1)
	go func() {
		errCh <- withLock(context.Background(), r, "k", "holder", Options{TTL: ttl, KeepAlive: true}, func(ctx context.Context) error {
			held = HeldContext(ctx)
			close(started)
			<-held.Done()
			return nil
		})
	}()
	start := time.Now()
	<-started

	select {
	case <-held.Done():
	case <-time.After(ttl):
		t.Fatal("HeldContext was never canceled while a renewal was blocked past the margin")
	}
	if elapsed := time.Since(start); elapsed >= ttl {
		t.Fatalf("HeldContext canceled at %v (>= ttl %v); the cancellation timer must not wait for the blocked renewal to return", elapsed, ttl)
	}
	if cause := context.Cause(held); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("context.Cause(held)=%v, want ErrLockLost", cause)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("holder: %v", err)
	}
}
