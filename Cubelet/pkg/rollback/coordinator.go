// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package rollback coordinates durable, single-owner cleanup tasks. Callers
// supply the resource lock and cleanup operation; scheduling never releases
// resources or forgets a task merely because its retry budget was exhausted.
package rollback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

type Record struct {
	Version   int    `json:"version"`
	ID        string `json:"sandbox_id"`
	Namespace string `json:"namespace"`
	RequestID string `json:"request_id"`
	Preparing bool   `json:"preparing"`
	// AllocationStarted is persisted before the create workflow can replace a
	// row or acquire resources. A crash before this marker must not run Destroy.
	AllocationStarted bool `json:"allocation_started,omitempty"`
	// Recovery is opaque caller metadata needed after the original row is gone.
	Recovery json.RawMessage `json:"recovery,omitempty"`
	// Completed is durable before journal removal, so a failed unlink/fsync
	// cannot turn a successful resume into cleanup after a restart.
	Completed bool      `json:"completed,omitempty"`
	Failures  int       `json:"failures"`
	NextRetry time.Time `json:"next_retry,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	Evidence  Evidence  `json:"evidence"`
}

type Options struct {
	Context           context.Context
	QuarantineCorrupt bool
	Interval          time.Duration
	Timeout           time.Duration
	FastAttempts      int
	SlowInterval      time.Duration
	Execute           func(context.Context, *Task) error
	OnPending         func(int)
	OnFailure         func(Record, error)
	OnDriverError     func(error)
}

type journalStore interface {
	save(Record) error
	remove(string) error
}

// PersistError is a journal write failure safe to return to a client.
// Error is a stable sentence; Unwrap retains the host path for node logs.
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
	blocked map[[sha256.Size]byte]struct{} // immutable quarantined filename hashes
	// Journal I/O is serialized by ID shard, independently of the task index.
	shards [256]sync.Mutex
	mu     sync.Mutex
	tasks  map[string]*Task
	// Immutable snapshots keep hot-path gate checks independent of journal I/O.
	index atomic.Value // map[string]*Task; published under mu
	store journalStore
	opts  Options
}

type Task struct {
	preparing atomic.Bool // read-side phase; journal I/O must not block List
	id        string      // immutable task identity, independent of record updates
	mu        sync.Mutex
	owner     *Coordinator
	record    Record
	// Keep scheduling and DELETE waiters independent of journal I/O under mu.
	attemptMu sync.Mutex
	done      chan struct{}
	err       error
}

// deferred errors describe scheduling failures, not failed resource cleanup.
type deferred struct{ error }

func (e deferred) Unwrap() error { return e.error }
func Defer(err error) error      { return deferred{err} }

func New(dir string, opts Options) (*Coordinator, error) {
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
	c := &Coordinator{tasks: make(map[string]*Task), blocked: make(map[[sha256.Size]byte]struct{}), opts: opts}
	var quarantine func(string, error)
	if opts.QuarantineCorrupt {
		quarantine = func(name string, err error) {
			if hash, valid := journalFilenameHash(name); valid {
				raw, decErr := hex.DecodeString(hash)
				if decErr == nil && len(raw) == sha256.Size {
					var key [sha256.Size]byte
					copy(key[:], raw)
					c.blocked[key] = struct{}{}
				}
			}
			if opts.OnDriverError != nil {
				opts.OnDriverError(err)
			}
		}
	}
	j, records, err := openJournal(dir, quarantine)
	if err != nil {
		return nil, err
	}
	c.store = j
	for _, r := range records {
		if c.Quarantined(r.ID) {
			continue
		}
		if r.Completed {
			// Removal is housekeeping once completion is durable. Never replay
			// resource cleanup, even if the filesystem still refuses removal.
			if err := j.remove(r.ID); err != nil && opts.OnDriverError != nil {
				opts.OnDriverError(fmt.Errorf("remove completed rollback journal %s: %w", r.ID, err))
			}
			continue
		}
		// A crash may have interrupted create before failover was scheduled.
		r.Preparing = false
		if err := j.save(r); err != nil {
			return nil, err
		}
		c.tasks[r.ID] = &Task{id: r.ID, owner: c, record: r}
	}
	c.publishTasks()
	return c, nil
}

func (c *Coordinator) lockID(id string) func() {
	hash := sha256.Sum256([]byte(id))
	mu := &c.shards[hash[0]]
	mu.Lock()
	return mu.Unlock
}

// Prepare commits the resume intent and any caller-owned recovery data before
// resource allocation can remove the original metadata. Allocation has not started.
func (c *Coordinator) Prepare(id, namespace, requestID string, recovery json.RawMessage) (*Task, error) {
	if id == "" {
		return nil, errors.New("empty rollback sandbox ID")
	}
	unlock := c.lockID(id)
	defer unlock()
	if c.Pending(id) {
		return nil, fmt.Errorf("rollback for %s is pending", id)
	}
	r := Record{Version: 1, ID: id, Namespace: namespace, RequestID: requestID, Preparing: true, Recovery: slices.Clone(recovery)}
	if err := c.store.save(r); err != nil {
		return nil, persistErr(err)
	}
	t := &Task{id: r.ID, owner: c, record: r}
	t.preparing.Store(true)
	c.mu.Lock()
	c.tasks[id] = t
	c.publishTasks()
	c.mu.Unlock()
	return t, nil
}

func (c *Coordinator) Quarantined(id string) bool {
	if len(c.blocked) == 0 {
		return false
	}
	_, ok := c.blocked[sha256.Sum256([]byte(id))]
	return ok
}

func (c *Coordinator) QuarantinedCount() int { return len(c.blocked) }

func (c *Coordinator) Pending(id string) bool { return c.Quarantined(id) || c.Task(id) != nil }

// Cleaning distinguishes rollback from a normal, in-progress resume without
// waiting for journal I/O.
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

// ID is immutable, so reading it never needs to copy the journal record.
func (t *Task) ID() string { return t.id }

// Preparing reports whether the create still owns the task.
func (t *Task) Preparing() bool { return t.preparing.Load() }

// RetryStatus is best-effort so diagnostics cannot delay a retry response.
func (t *Task) RetryStatus() (preparing bool, failures int, next time.Time) {
	if !t.mu.TryLock() {
		return t.Preparing(), 0, time.Time{}
	}
	defer t.mu.Unlock()
	return t.record.Preparing, t.record.Failures, t.record.NextRetry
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
	e.Identities = mergeIdentities(e.Identities, t.record.Evidence.Identities)
	t.record.Evidence = cloneEvidence(e)
	err := t.owner.store.save(t.record)
	return cloneEvidence(t.record.Evidence), err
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

// BeginAllocation must commit before the create workflow can replace a row
// or acquire resources. An interrupted, untouched intent needs no teardown.
func (t *Task) BeginAllocation() error {
	unlock := t.owner.lockID(t.id)
	defer unlock()
	if !t.owner.Current(t) {
		return fmt.Errorf("rollback task for %s is no longer current", t.id)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.record.Preparing {
		return fmt.Errorf("rollback task for %s has already entered cleanup", t.id)
	}
	r := t.record
	r.AllocationStarted = true
	if err := t.owner.store.save(r); err != nil {
		return persistErr(err)
	}
	t.record = r
	return nil
}

// Activate transfers a prepared create to cleanup. Even a failed write keeps
// the in-memory gate; the earlier durable create intent covers restart recovery.
func (c *Coordinator) Activate(id string) error {
	unlock := c.lockID(id)
	t := c.Task(id)
	if t == nil {
		unlock()
		return fmt.Errorf("no prepared rollback for %s", id)
	}
	t.mu.Lock()
	t.record.Preparing = false
	t.preparing.Store(false)
	err := c.store.save(t.record)
	t.mu.Unlock()
	unlock()
	c.mu.Lock()
	c.publishTasks()
	c.mu.Unlock()
	c.start(t, false)
	return err
}

// AllocationStarted reports whether the create workflow was entered.
func (t *Task) AllocationStarted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.record.AllocationStarted
}

// Complete publishes the synced completion record before removing the journal.
// A failure before rename leaves the intent pending. After rename, directory
// sync/removal failures are reported without reactivating resource cleanup.
// The caller must hold the sandbox lifecycle lock for successful create.
func (c *Coordinator) Complete(t *Task) error {
	unlock := c.lockID(t.id)
	var housekeepingErr error
	defer func() {
		unlock()
		if housekeepingErr != nil && c.opts.OnDriverError != nil {
			c.opts.OnDriverError(housekeepingErr)
		}
	}()
	id := t.id
	if !c.Current(t) {
		return nil
	}
	t.mu.Lock()
	completed := t.record
	completed.Completed = true
	completed.Preparing = false
	if err := c.store.save(completed); err != nil {
		var published *publishedRecordError
		if !errors.As(err, &published) {
			t.mu.Unlock()
			return persistErr(err)
		}
		housekeepingErr = fmt.Errorf("sync published completion for %s: %w", id, err)
	}
	t.record = completed
	t.mu.Unlock()
	// Retain the completion file if its directory sync failed, rather than
	// unlinking the only on-disk proof of success. Recovery can remove it later.
	if housekeepingErr == nil {
		if err := c.store.remove(id); err != nil {
			housekeepingErr = fmt.Errorf("remove completed rollback journal %s: %w", id, err)
		}
	}
	c.mu.Lock()
	delete(c.tasks, id)
	c.publishTasks()
	c.mu.Unlock()
	return nil
}

// Join lets DELETE wait for active cleanup or immediately retry a quarantined
// task. Caller cancellation stops waiting, not the shared cleanup operation.
func (c *Coordinator) Join(ctx context.Context, id string) error {
	if c.Quarantined(id) {
		return fmt.Errorf("rollback journal for %s is quarantined; operator recovery required", id)
	}
	t := c.Task(id)
	if t == nil {
		return nil
	}
	// Preparing is published independently of journal I/O. DELETE must not
	// wait on a live create's journal write just to decline taking it over.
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
			// a retired attempt must not recreate or overwrite a newer journal.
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
				err = errors.Join(err, c.store.save(t.record))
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
	if t.AllocationStarted() {
		err = c.opts.Execute(ctx, t)
	}
	if err == nil {
		err = c.Complete(t)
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
