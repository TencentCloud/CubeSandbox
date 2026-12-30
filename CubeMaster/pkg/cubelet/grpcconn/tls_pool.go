// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package grpcconn

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/workpool"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
)

type poolKey struct {
	ua, addr string
}

// A cold dial publishes a pool, never a shared lease. Closing done publishes
// the outcome to current waiters; later callers may retry after a failure.
type coldDial struct {
	done chan struct{}
	err  error
}

type tlsWorkerPool struct {
	ctx                    context.Context
	store                  *managementauth.Store
	cleaners               workpool.WorkerPool
	interval, drainTimeout time.Duration

	// A snapshot owns a whole generation of (UA, address) pools. A distinct
	// pointer per acquisition lets eviction invalidate a dial or cache hit
	// until the lease has passed its final check.
	mu       sync.Mutex
	snapshot *managementauth.Snapshot
	cache    map[poolKey]grpcpool.Pool
	dialing  map[poolKey]*coldDial
	pending  map[*poolKey]bool
	draining map[grpcpool.Pool]string
}

// InitTLS starts the worker pool in strict mode for the process lifetime.
func InitTLS(ctx context.Context, store *managementauth.Store) error {
	if store == nil {
		return errors.New("missing management TLS store")
	}
	// Startup can take longer than the refresh grace period.
	if _, err := store.Reload(); err != nil {
		return err
	}
	snapshot, err := store.Current()
	if err != nil {
		return err
	}
	CubeLog.WithContext(ctx).Infof("Cubelet management transport: mTLS revision %d", snapshot.Revision())
	wc := newTLSWorkerPool(ctx, store, config.GetConfig().CubeletConf)
	connPool = &workerGrpcConnPool{ctx: ctx, strict: wc}
	recov.GoWithRetry(wc.checkWorkerConn, 1000)
	recov.GoWithRetry(func() {
		store.Watch(ctx, func(err error) {
			wc.mu.Lock()
			current, currentErr := wc.refreshLocked()
			wc.mu.Unlock()
			if err != nil {
				CubeLog.WithContext(ctx).Errorf("worker management TLS reload failed: %v", err)
			} else if currentErr == nil {
				CubeLog.WithContext(ctx).Infof("worker management TLS revision %d active", current.Revision())
			}
		})
	}, 1000)
	return nil
}

func newTLSWorkerPool(ctx context.Context, store *managementauth.Store, cfg *config.CubeletConf) *tlsWorkerPool {
	// AppSnapshot can extend its RPC deadline up to 15 minutes for probes.
	seconds := max(cfg.CommonTimeoutInsec, cfg.CreateTimeoutInsec, cfg.CreateImageTimeoutInSec, cfg.AppSnapshotTimeoutInSec)
	return &tlsWorkerPool{
		ctx:          ctx,
		store:        store,
		cleaners:     workpool.NewWorkerPool(max(1, cfg.Grpc.CleanConnTaskRoutinePoolSize)),
		interval:     time.Duration(cfg.Grpc.CleanConnTaskIntervalInMin) * time.Minute,
		drainTimeout: max(15*time.Minute, time.Duration(seconds)*time.Second) + time.Minute,
		cache:        make(map[poolKey]grpcpool.Pool),
		dialing:      make(map[poolKey]*coldDial),
		pending:      make(map[*poolKey]bool),
		draining:     make(map[grpcpool.Pool]string),
	}
}

func (wc *tlsWorkerPool) checkWorkerConn() {
	ticker := time.NewTicker(wc.interval)
	defer ticker.Stop()
	for {
		select {
		case <-wc.ctx.Done():
			wc.closeMatching("")
			return
		case now := <-ticker.C:
			ttl := time.Duration(config.GetConfig().CubeletConf.Grpc.ConnExpireTimeInSec) * time.Second
			wc.sweep(now.Add(-ttl))
		}
	}
}

func (wc *tlsWorkerPool) sweep(before time.Time) {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	wc.retireLocked(before)
}

// refreshLocked also runs on acquisition. A watcher notification may lag
// behind the store's atomic publication of a new snapshot.
func (wc *tlsWorkerPool) refreshLocked() (*managementauth.Snapshot, error) {
	if err := wc.ctx.Err(); err != nil {
		return nil, err
	}
	current, err := wc.store.Current()
	if current != wc.snapshot {
		wc.snapshot = current
		for key := range wc.dialing {
			wc.finishDialLocked(key, err)
		}
		wc.retireLocked(time.Time{})
	}
	return current, err
}

func (wc *tlsWorkerPool) finishDialLocked(key poolKey, err error) {
	d := wc.dialing[key]
	delete(wc.dialing, key)
	d.err = err
	close(d.done)
}

// A zero cutoff retires the entire generation. Detach first, since
// GracefulStop waits for leases but does not itself exclude new borrowers.
func (wc *tlsWorkerPool) retireLocked(before time.Time) {
	var retired []grpcpool.Pool
	for key, p := range wc.cache {
		if !before.IsZero() {
			active, ref := p.GetActiveTimeAndRef()
			if ref != 0 || !active.Before(before) {
				continue
			}
		}
		delete(wc.cache, key)
		wc.draining[p] = key.addr
		retired = append(retired, p)
	}
	if len(retired) == 0 {
		return
	}
	// Exec can block on the worker limit. Queue this batch outside the lock
	// and count time in that queue against the same drain deadline.
	deadline := time.Now().Add(wc.drainTimeout)
	recov.GoWithRecover(func() {
		for _, p := range retired {
			wc.cleaners.Exec(func() {
				p.GracefulStop(time.Until(deadline))
				wc.mu.Lock()
				delete(wc.draining, p)
				wc.mu.Unlock()
				if _, ref := p.GetActiveTimeAndRef(); ref > 0 {
					CubeLog.WithContext(wc.ctx).Warnf("worker pool drain timed out with %d outstanding leases", ref)
				}
			})
		}
	})
}

func (wc *tlsWorkerPool) get(ctx context.Context, addr string) (grpcpool.Conn, error) {
	key := poolKey{ua: constants.GetUA(ctx), addr: addr}
	defer func() {
		wc.mu.Lock()
		delete(wc.pending, &key)
		wc.mu.Unlock()
	}()

	var previous *managementauth.Snapshot
	for {
		wc.mu.Lock()
		if previous == nil {
			wc.pending[&key] = true
		} else if !wc.pending[&key] {
			wc.mu.Unlock()
			return nil, grpcpool.ErrClosed
		}
		snap, err := wc.refreshLocked()
		if err != nil {
			wc.mu.Unlock()
			return nil, err
		}
		// Rotation can occur after a successful dial wakes waiters but
		// before they regain the lock. Do not retry a canceled request
		// across generations, even when the old dial succeeded.
		if previous != nil && previous != snap && ctx.Err() != nil {
			wc.mu.Unlock()
			return nil, ctx.Err()
		}
		previous = snap
		cached := wc.cache[key]
		var dial *coldDial
		if cached == nil {
			if d := wc.dialing[key]; d != nil {
				wc.mu.Unlock()
				// As for a direct dial, a cleanup RPC can outlive its
				// caller. The dial has its own bounded transport deadline.
				select {
				case <-wc.ctx.Done():
					return nil, wc.ctx.Err()
				case <-d.done:
				}
				if d.err != nil {
					return nil, d.err
				}
				continue // recheck eviction and borrow a separate lease
			}
			dial = &coldDial{done: make(chan struct{})}
			wc.dialing[key] = dial
		}
		wc.mu.Unlock()

		// Borrow before publishing so cache hits and new dials share one check.
		p := cached
		var lease grpcpool.Conn
		if p == nil {
			p, err = wc.dial(key, snap)
		}
		created := cached == nil && err == nil
		if err == nil {
			lease, err = p.Get()
		}

		wc.mu.Lock()
		current, poolErr := wc.refreshLocked()
		if poolErr == nil && !wc.pending[&key] {
			poolErr = grpcpool.ErrClosed
		}
		// After eviction or rotation, an older completion must not
		// publish into, or wake waiters for, a replacement dial.
		owner := dial != nil && wc.dialing[key] == dial
		valid := poolErr == nil && current == snap && wc.cache[key] == cached && (dial == nil || owner)
		if valid && created && err == nil {
			wc.cache[key] = p
		}
		if owner {
			if poolErr != nil {
				wc.finishDialLocked(key, poolErr)
			} else {
				wc.finishDialLocked(key, err)
			}
		}
		wc.mu.Unlock()
		if valid && err == nil {
			return lease, nil
		}

		// Only a private candidate belongs to this caller.
		if lease != nil {
			_ = lease.Close()
		}
		if created {
			_ = p.Close()
		}
		if poolErr != nil {
			return nil, poolErr
		}
		if valid {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// An empty address is reserved for process shutdown.
func (wc *tlsWorkerPool) closeMatching(addr string) {
	var pools []grpcpool.Pool
	wc.mu.Lock()
	for key := range wc.dialing {
		if addr == "" || addr == key.addr {
			wc.finishDialLocked(key, grpcpool.ErrClosed)
		}
	}
	for key := range wc.pending {
		if addr == "" || addr == key.addr {
			delete(wc.pending, key)
		}
	}
	for key, p := range wc.cache {
		if addr == "" || addr == key.addr {
			delete(wc.cache, key)
			pools = append(pools, p)
		}
	}
	for p, target := range wc.draining {
		if addr == "" || addr == target {
			delete(wc.draining, p)
			pools = append(pools, p)
		}
	}
	wc.mu.Unlock()
	for _, p := range pools {
		_ = p.Close()
	}
}
