// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package rollback coordinates single-owner resume cleanup tasks. Callers
// supply the resource lock and cleanup operation; scheduling never releases
// resources or forgets a task merely because its retry budget was exhausted.
package rollback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type Identity struct {
	PID       int    `json:"pid"`
	StartTime uint64 `json:"start_time"`
	// Reapable authorizes signaling this identity after evidence is persisted.
	// A bare endpoint/status PID cannot grant this permission; a shim-written
	// bundle PID or an already verified saved identity can.
	Reapable bool `json:"reapable,omitempty"`
}

type Candidate struct {
	PID      int       `json:"pid"`
	Source   string    `json:"source"`
	Trusted  bool      `json:"trusted"`
	Reapable bool      `json:"reapable,omitempty"`
	Identity *Identity `json:"identity,omitempty"`
}

type Evidence struct {
	Identities []Identity  `json:"identities,omitempty"`
	Unresolved []Candidate `json:"unresolved,omitempty"`
	// A non-nil zero time is an intent whose age is unknown: it cannot expire.
	SpawnIntent *time.Time `json:"spawn_intent,omitempty"`
}

// Record is the persisted resume intent. Its presence means allocation may
// have started; deleting it is the completion commit.
type Record struct {
	Version   int    `json:"version"`
	ID        string `json:"sandbox_id"`
	Namespace string `json:"namespace"`
	RequestID string `json:"request_id"`
	// Recovery is opaque caller metadata needed after the original row is gone.
	Recovery json.RawMessage `json:"recovery,omitempty"`
	// Evidence is populated only on the failure cleanup path.
	Evidence Evidence `json:"evidence"`

	// Cleaned is written only after a failed resume has been rolled back.
	// A recovered marker needs only removal, never another Destroy.
	Cleaned bool `json:"cleaned,omitempty"`

	// Scheduling state is process-local; restart retries immediately.
	Failures  int       `json:"-"`
	NextRetry time.Time `json:"-"`
	LastError string    `json:"-"`
}

type Options struct {
	Context      context.Context
	Interval     time.Duration
	Timeout      time.Duration
	FastAttempts int
	SlowInterval time.Duration
	Execute      func(context.Context, *Task) error
	OnPending    func(int)
	OnFailure    func(Record, error)
}

// Store persists in-flight resume intents. The production CubeStore bbolt is
// NoSync: records survive process crashes but are not power-loss durable.
type Store interface {
	LoadAll() (records []Record, quarantined map[string]struct{}, err error)
	Save(Record) error
	Remove(id string) error
}

// PersistError is a store write failure safe to return to a client.
// Error is a stable sentence; Unwrap retains the host cause for node logs.
type PersistError struct{ Err error }

func (e *PersistError) Error() string { return "failed to persist resume rollback state" }
func (e *PersistError) Unwrap() error { return e.Err }

func persistErr(err error) error {
	if err == nil {
		return nil
	}
	return &PersistError{Err: err}
}

type Coordinator struct {
	// Store I/O is serialized by ID shard, independently of the task index.
	shards [256]sync.Mutex
	mu     sync.Mutex
	tasks  map[string]*Task
	// Immutable snapshots keep hot-path gate checks independent of store I/O.
	index atomic.Value // map[string]*Task; published under mu
	store Store
	opts  Options

	quarantined map[string]struct{} // immutable after startup, never scheduled
}

type Task struct {
	preparing atomic.Bool // read-side phase; store I/O must not block List
	id        string      // immutable task identity, independent of record updates
	mu        sync.Mutex
	owner     *Coordinator
	record    Record
	// allocated is true after BeginAllocation saved the intent or when the task
	// was recovered from the store.
	allocated bool
	// cleaned also covers a local cleanup whose marker has not yet been saved.
	cleaned atomic.Bool
	// Keep scheduling and DELETE waiters independent of store I/O under mu.
	attemptMu sync.Mutex
	done      chan struct{}
	err       error
}

// deferred errors describe scheduling failures, not failed resource cleanup.
type deferred struct{ error }

func (e deferred) Unwrap() error { return e.error }
func Defer(err error) error      { return deferred{err} }

func New(store Store, opts Options) (*Coordinator, error) {
	if store == nil {
		return nil, errors.New("rollback store is required")
	}
	if opts.Execute == nil {
		return nil, errors.New("rollback executor is required")
	}
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	if opts.Interval <= 0 {
		opts.Interval = 10 * time.Second
	}
	if opts.Timeout <= 0 {
		opts.Timeout = time.Minute
	}
	if opts.FastAttempts <= 0 {
		opts.FastAttempts = 60
	}
	if opts.SlowInterval <= 0 {
		opts.SlowInterval = 10 * time.Minute
	}
	c := &Coordinator{tasks: make(map[string]*Task), opts: opts, store: store}
	records, quarantined, err := store.LoadAll()
	if err != nil {
		return nil, err
	}
	c.quarantined = quarantined
	for _, r := range records {
		t := &Task{id: r.ID, owner: c, record: r, allocated: true}
		t.cleaned.Store(r.Cleaned)
		c.tasks[r.ID] = t
	}
	c.publishTasks()
	return c, nil
}

func (c *Coordinator) lockID(id string) func() {
	mu := &c.shards[byte(crc32.ChecksumIEEE([]byte(id)))]
	mu.Lock()
	return mu.Unlock
}

// Prepare registers an in-memory intent before allocation. It writes nothing:
// until BeginAllocation acquires the workflow limiter there is no side effect
// to recover, and a crash during this window leaves the PAUSED row untouched.
func (c *Coordinator) Prepare(id, namespace, requestID string, recovery json.RawMessage) (*Task, error) {
	if id == "" {
		return nil, errors.New("empty rollback sandbox ID")
	}
	unlock := c.lockID(id)
	defer unlock()
	if c.Pending(id) {
		return nil, fmt.Errorf("rollback for %s is pending", id)
	}
	r := Record{Version: 1, ID: id, Namespace: namespace, RequestID: requestID, Recovery: slices.Clone(recovery)}
	t := &Task{id: r.ID, owner: c, record: r}
	t.preparing.Store(true)
	c.mu.Lock()
	c.tasks[id] = t
	c.publishTasks()
	c.mu.Unlock()
	return t, nil
}

// QuarantinedCount is fixed until Cubelet reloads the store on restart.
func (c *Coordinator) QuarantinedCount() int { return len(c.quarantined) }

func (c *Coordinator) Quarantined(id string) bool {
	if len(c.quarantined) == 0 {
		return false
	}
	_, blocked := c.quarantined[id]
	return blocked
}

func (c *Coordinator) Pending(id string) bool {
	return c.Quarantined(id) || c.Task(id) != nil
}

// Cleaning distinguishes rollback from an in-progress resume without waiting
// for store I/O.
func (c *Coordinator) Cleaning(id string) bool {
	t := c.Task(id)
	return c.Quarantined(id) || (t != nil && !t.Preparing())
}

func (c *Coordinator) Task(id string) *Task {
	if index := c.index.Load(); index != nil {
		return index.(map[string]*Task)[id]
	}
	return nil
}

func (c *Coordinator) Current(t *Task) bool { return t != nil && c.Task(t.id) == t }

// ID is immutable, so reading it never needs to copy the record.
func (t *Task) ID() string { return t.id }

// Preparing reports whether the create still owns the task.
func (t *Task) Preparing() bool { return t.preparing.Load() }

// RetryStatus is best-effort so diagnostics cannot delay a retry response.
func (t *Task) RetryStatus() (preparing bool, failures int, next time.Time) {
	if !t.mu.TryLock() {
		return t.Preparing(), 0, time.Time{}
	}
	defer t.mu.Unlock()
	return t.Preparing(), t.record.Failures, t.record.NextRetry
}

func (t *Task) Snapshot() Record {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.record
	r.Recovery = slices.Clone(r.Recovery)
	r.Evidence = cloneEvidence(r.Evidence)
	return r
}

func cloneEvidence(e Evidence) Evidence {
	e.Identities = slices.Clone(e.Identities)
	e.Unresolved = slices.Clone(e.Unresolved)
	for i := range e.Unresolved {
		if p := e.Unresolved[i].Identity; p != nil {
			v := *p
			e.Unresolved[i].Identity = &v
		}
	}
	if e.SpawnIntent != nil {
		v := *e.SpawnIntent
		e.SpawnIntent = &v
	}
	return e
}

// Remember must succeed BEFORE removing the bundle or any other PID source.
// Known identities survive every attempt; unresolved candidates are replaced
// only with the collector's freshly revalidated verdicts.
func (t *Task) Remember(e Evidence) (Evidence, error) {
	// Pin ownership across the write so a completed task cannot overwrite a
	// later intent for the same ID. Lock order is ID shard, then task.
	unlock := t.owner.lockID(t.id)
	defer unlock()
	if !t.owner.Current(t) {
		return Evidence{}, fmt.Errorf("rollback task for %s is no longer current", t.id)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.allocated {
		return Evidence{}, fmt.Errorf("rollback task for %s has not entered allocation", t.id)
	}
	e.Identities = mergeIdentities(e.Identities, t.record.Evidence.Identities)
	t.record.Evidence = cloneEvidence(e)
	if err := t.owner.store.Save(t.record); err != nil {
		return cloneEvidence(t.record.Evidence), persistErr(err)
	}
	return cloneEvidence(t.record.Evidence), nil
}

// mergeIdentities unions by (PID, StartTime). Reapable is sticky: a trusted
// source may promote an identity, and a weaker copy cannot demote it.
func mergeIdentities(next, prev []Identity) []Identity {
	type key struct {
		pid   int
		start uint64
	}
	index := make(map[key]int, len(next)+len(prev))
	out := make([]Identity, 0, len(next)+len(prev))
	add := func(id Identity) {
		k := key{id.PID, id.StartTime}
		if i, ok := index[k]; ok {
			if id.Reapable {
				out[i].Reapable = true
			}
			return
		}
		index[k] = len(out)
		out = append(out, id)
	}
	for _, id := range next {
		add(id)
	}
	for _, id := range prev {
		add(id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// BeginAllocation is the single hot-path write. It saves the intent before
// the create workflow can replace a row or acquire resources.
func (t *Task) BeginAllocation() error {
	unlock := t.owner.lockID(t.id)
	defer unlock()
	if !t.owner.Current(t) {
		return fmt.Errorf("rollback task for %s is no longer current", t.id)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.Preparing() {
		return fmt.Errorf("rollback task for %s has already entered cleanup", t.id)
	}
	if t.allocated {
		return nil
	}
	if err := t.owner.store.Save(t.record); err != nil {
		return persistErr(err)
	}
	t.allocated = true
	return nil
}

// Activate transfers a prepared create to cleanup using only memory state:
// a persisted intent already records that cleanup is required after restart.
func (c *Coordinator) Activate(id string) error {
	unlock := c.lockID(id)
	t := c.Task(id)
	if t == nil {
		unlock()
		return fmt.Errorf("no prepared rollback for %s", id)
	}
	t.preparing.Store(false)
	unlock()
	c.mu.Lock()
	c.publishTasks()
	c.mu.Unlock()
	c.start(t, false)
	return nil
}

// AllocationStarted reports whether the create workflow was entered.
func (t *Task) AllocationStarted() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.allocated
}

// Complete retires a successful or untouched create by deleting its intent.
// The caller must hold the sandbox lifecycle lock.
func (c *Coordinator) Complete(t *Task) error {
	return c.complete(t, false)
}

// CompleteCleanup commits the result of synchronous or background rollback.
// Never mark a successful resume as cleaned if its commit fails.
func (c *Coordinator) CompleteCleanup(t *Task) error {
	return c.complete(t, true)
}

func (c *Coordinator) complete(t *Task, cleanup bool) error {
	if t == nil {
		return nil
	}
	unlock := c.lockID(t.id)
	defer unlock()
	if !c.Current(t) {
		return nil
	}
	if t.AllocationStarted() {
		// The marker protects against replay if removal fails. A successful
		// removal commits completion even when the marker could not be saved.
		var markerErr error
		if cleanup {
			markerErr = t.markCleaned()
		}
		if err := c.store.Remove(t.id); err != nil {
			return persistErr(errors.Join(markerErr, err))
		}
	}
	c.mu.Lock()
	delete(c.tasks, t.id)
	c.publishTasks()
	c.mu.Unlock()
	return nil
}

// Caller holds the ID shard. Remember success in memory even when the store
// is unavailable, so a retry in this process only retries persistence.
func (t *Task) markCleaned() error {
	t.cleaned.Store(true)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.record.Cleaned {
		return nil
	}
	r := t.record
	r.Cleaned = true
	if err := t.owner.store.Save(r); err != nil {
		return err
	}
	t.record = r
	return nil
}

// Join lets DELETE wait for active cleanup or immediately retry a pending
// task. Caller cancellation stops waiting, not the shared cleanup operation.
func (c *Coordinator) Join(ctx context.Context, id string) error {
	if c.Quarantined(id) {
		return fmt.Errorf("resume intent for %s is quarantined; repair the record and restart Cubelet", id)
	}
	t := c.Task(id)
	if t == nil {
		return nil
	}
	// Preparing is published independently of store I/O. DELETE must not wait
	// on a live create's store write just to decline taking it over.
	done := c.start(t, true)
	if done == nil {
		return Defer(fmt.Errorf("resume for %s is still preparing", id))
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
	}
	current := c.Task(id)
	if current == nil {
		return nil
	}
	if current != t {
		return Defer(fmt.Errorf("cleanup task for %s was replaced", id))
	}
	t.attemptMu.Lock()
	defer t.attemptMu.Unlock()
	return t.err
}

func (c *Coordinator) start(t *Task, force bool) <-chan struct{} {
	t.attemptMu.Lock()
	defer t.attemptMu.Unlock()
	if !c.Current(t) {
		done := make(chan struct{})
		close(done)
		return done
	}
	if t.done != nil {
		return t.done
	}
	// Only activation can end Preparing. DELETE may bypass backoff but
	// cannot take ownership from a live create.
	if t.Preparing() {
		return nil
	}
	if !force {
		// A busy record can wait for the next tick without stalling other IDs.
		if !t.mu.TryLock() {
			return nil
		}
		backoff := time.Now().Before(t.record.NextRetry)
		t.mu.Unlock()
		if backoff {
			return nil
		}
	}
	done := make(chan struct{})
	t.done = done
	go c.execute(t, done)
	return done
}

func (c *Coordinator) execute(t *Task, done chan struct{}) {
	var err error
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("rollback panic: %v", p)
		}
		if err != nil && c.opts.Context.Err() != nil {
			err = Defer(err)
		}
		if err != nil && !IsDeferred(err) {
			// Pin ownership across failure bookkeeping just as Remember does:
			// a retired attempt must not recreate or overwrite a newer task.
			unlock := c.lockID(t.id)
			current := c.Current(t)
			if current {
				t.mu.Lock()
				t.record.Failures++
				t.record.LastError = err.Error()
				if len(t.record.LastError) > 4096 {
					t.record.LastError = t.record.LastError[:4096]
				}
				if t.record.Failures >= c.opts.FastAttempts {
					t.record.NextRetry = time.Now().Add(c.opts.SlowInterval)
				}
				t.mu.Unlock()
			}
			unlock()
			if current && c.opts.OnFailure != nil {
				c.opts.OnFailure(t.Snapshot(), err)
			}
		}
		t.attemptMu.Lock()
		t.err = err
		t.done = nil
		close(done)
		t.attemptMu.Unlock()
	}()
	if !c.Current(t) {
		return
	}
	ctx, cancel := context.WithTimeout(c.opts.Context, c.opts.Timeout)
	defer cancel()
	if t.AllocationStarted() && !t.cleaned.Load() {
		err = c.opts.Execute(ctx, t)
	}
	if err == nil {
		err = c.CompleteCleanup(t)
	}
}

func (c *Coordinator) Tick() {
	c.mu.Lock()
	tasks := make([]*Task, 0, len(c.tasks))
	for _, t := range c.tasks {
		tasks = append(tasks, t)
	}
	c.mu.Unlock()
	for _, t := range tasks {
		c.start(t, false)
	}
}

func (c *Coordinator) Run() {
	ticker := time.NewTicker(c.opts.Interval)
	defer ticker.Stop()
	for {
		c.Tick()
		select {
		case <-c.opts.Context.Done():
			return
		case <-ticker.C:
		}
	}
}

// Called under c.mu, except during construction before the object is published.
func (c *Coordinator) publishTasks() {
	snap := maps.Clone(c.tasks)
	c.index.Store(snap)
	if c.opts.OnPending != nil {
		n := 0
		for _, t := range snap {
			if t != nil && !t.Preparing() {
				n++
			}
		}
		c.opts.OnPending(n)
	}
}

// IsDeferred reports a scheduling delay that must not consume the cleanup budget.
// Every joined child has to be deferred; one real failure is not hidden.
func IsDeferred(err error) bool {
	if err == nil {
		return false
	}
	switch e := err.(type) {
	case deferred:
		return true
	case interface{ WrappedErrors() []error }:
		return allDeferred(e.WrappedErrors())
	case interface{ Unwrap() []error }:
		return allDeferred(e.Unwrap())
	case interface{ RetryWithoutPenalty() bool }:
		return e.RetryWithoutPenalty()
	case interface{ Unwrap() error }:
		return IsDeferred(e.Unwrap())
	default:
		return false
	}
}

func allDeferred(children []error) bool {
	if len(children) == 0 {
		return false
	}
	for _, child := range children {
		if !IsDeferred(child) {
			return false
		}
	}
	return true
}
