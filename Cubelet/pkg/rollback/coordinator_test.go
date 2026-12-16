// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package rollback

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustCoordinator(t *testing.T, dir string, opts Options) *Coordinator {
	t.Helper()
	if opts.Execute == nil {
		opts.Execute = func(context.Context, *Task) error { return nil }
	}
	c, err := New(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustPrepare(t *testing.T, c *Coordinator, id string) *Task {
	t.Helper()
	task, err := c.Prepare(id, "default", "request", nil)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func mustAllocate(t *testing.T, c *Coordinator, id string) *Task {
	t.Helper()
	task := mustPrepare(t, c, id)
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	return task
}

type retryableCleanupError struct{ error }

func (retryableCleanupError) RetryWithoutPenalty() bool { return true }

func TestDeferredErrorTreePreservesRealFailures(t *testing.T) {
	delay := retryableCleanupError{errors.New("intent still pending")}
	if !IsDeferred(delay) || !IsDeferred(errors.Join(delay, Defer(errors.New("lock busy")))) {
		t.Fatal("scheduling delays must not consume the failure budget")
	}
	if IsDeferred(errors.Join(delay, errors.New("storage failed"))) {
		t.Fatal("a scheduling delay hid a real cleanup failure")
	}
}

func TestPersistErrorIsSanitizedAndRetainsCause(t *testing.T) {
	cause := &os.PathError{Op: "write", Path: "/private/rollback/task.json", Err: os.ErrPermission}
	err := persistErr(cause)
	if err.Error() != "failed to persist resume rollback state" || !errors.Is(err, cause) {
		t.Fatalf("persistence error lost its stable message or diagnostic cause: %v", err)
	}
}

func TestJournalRecoversCreateIntentAndRuntimeEvidence(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustAllocate(t, c, "sandbox")
	intent := time.Time{}
	e := Evidence{
		Identities:  []Identity{{PID: 42, StartTime: 123}},
		Unresolved:  []Candidate{{PID: 43, Source: "bundle", Trusted: true, Identity: &Identity{PID: 43, StartTime: 456}}},
		SpawnIntent: &intent,
	}
	if _, err := task.Remember(e); err != nil {
		t.Fatal(err)
	}
	// No Activate: emulate a crash after create started, before failover.
	recovered := mustCoordinator(t, dir, Options{})
	loaded := recovered.Task("sandbox")
	if loaded == nil {
		t.Fatal("durable gate was lost")
	}
	r := loaded.Snapshot()
	if r.Preparing || !reflect.DeepEqual(e, r.Evidence) {
		t.Fatalf("recovered record = %+v", r)
	}
	// Neither the caller nor a snapshot can mutate the stored process identity.
	r.Evidence.Unresolved[0].Identity.StartTime++
	if loaded.Snapshot().Evidence.Unresolved[0].Identity.StartTime != 456 {
		t.Fatal("snapshot aliases task state")
	}
	if _, err := loaded.Remember(Evidence{}); err != nil {
		t.Fatal(err)
	}
	if len(loaded.Snapshot().Evidence.Identities) != 1 {
		t.Fatal("verified identity lost on retry")
	}
	if err := recovered.Join(t.Context(), "sandbox"); err != nil {
		t.Fatal(err)
	}
	if mustCoordinator(t, dir, Options{}).Pending("sandbox") {
		t.Fatal("successful cleanup left a durable gate")
	}
}

func TestJournalFailurePreventsAdmissionAndEvidenceLoss(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	c := mustCoordinator(t, dir, Options{})
	task := mustAllocate(t, c, "sandbox")
	// Replace the directory, simulating an unavailable journal filesystem.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e := Evidence{Identities: []Identity{{PID: 42, StartTime: 123}}}
	if _, err := task.Remember(e); err == nil {
		t.Fatal("teardown must fail if evidence cannot be persisted")
	}
	if !c.Pending("sandbox") || len(task.Snapshot().Evidence.Identities) != 1 {
		t.Fatal("in-memory safety evidence was discarded")
	}
	fresh := mustPrepare(t, c, "new")
	var persist *PersistError
	if err := fresh.BeginAllocation(); !errors.As(err, &persist) || fresh.AllocationStarted() {
		t.Fatalf("must not allocate resources without a durable intent: %v", err)
	}
}

func TestTransientSchedulingDoesNotQuarantineAndDeleteBypassesDelay(t *testing.T) {
	var mode atomic.Int32
	var calls atomic.Int32
	c := mustCoordinator(t, t.TempDir(), Options{
		FastAttempts: 2, SlowInterval: time.Hour,
		Execute: func(context.Context, *Task) error {
			calls.Add(1)
			switch mode.Load() {
			case 0:
				return Defer(errors.New("limiter saturated / lifecycle lock busy"))
			case 1:
				return errors.New("runtime still alive")
			default:
				return nil
			}
		},
	})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, c.store.(*journal).dir, c.opts)
	task = c.Task("sandbox")
	for range 65 {
		if c.Join(t.Context(), "sandbox") == nil {
			t.Fatal("expected deferred cleanup")
		}
	}
	if r := task.Snapshot(); r.Failures != 0 || !r.NextRetry.IsZero() {
		t.Fatalf("scheduling failures spent cleanup budget: %+v", r)
	}
	mode.Store(1)
	for range 2 {
		if c.Join(t.Context(), "sandbox") == nil {
			t.Fatal("expected cleanup failure")
		}
	}
	r := task.Snapshot()
	if r.Failures != 2 || !r.NextRetry.After(time.Now()) {
		t.Fatalf("cleanup failure did not escalate: %+v", r)
	}
	before := calls.Load()
	c.Tick()
	if calls.Load() != before {
		t.Fatal("normal driver ignored quarantine delay")
	}
	mode.Store(2)
	if err := c.Join(t.Context(), "sandbox"); err != nil {
		t.Fatal(err)
	}
	if c.Pending("sandbox") {
		t.Fatal("explicit DELETE did not recover quarantined task")
	}
}

func TestConcurrentDeleteJoinsOneCleanupAndCancellationDoesNotStopIt(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	c := mustCoordinator(t, t.TempDir(), Options{Execute: func(ctx context.Context, _ *Task) error {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if err := c.Activate("sandbox"); err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if err := c.Join(ctx, "sandbox"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("join = %v", err)
	}
	if !c.Pending("sandbox") {
		t.Fatal("caller cancellation discarded shared cleanup")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- c.Join(t.Context(), "sandbox") }()
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("cleanup executed %d times", calls.Load())
	}
}

func TestExecutorPanicKeepsDurableTaskAndAllowsRetry(t *testing.T) {
	var calls atomic.Int32
	c := mustCoordinator(t, t.TempDir(), Options{Execute: func(context.Context, *Task) error {
		if calls.Add(1) == 1 {
			panic("broken cleanup")
		}
		return nil
	}})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, c.store.(*journal).dir, c.opts)
	task = c.Task("sandbox")
	if err := c.Join(t.Context(), "sandbox"); err == nil {
		t.Fatal("panic treated as cleanup success")
	}
	if task.Snapshot().Failures != 1 || !c.Pending("sandbox") {
		t.Fatal("panic lost cleanup state")
	}
	if err := c.Join(t.Context(), "sandbox"); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptJournalFailsClosed(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	if err := os.WriteFile(c.store.(*journal).path("broken"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir, Options{Execute: func(context.Context, *Task) error { return nil }}); err == nil {
		t.Fatal("corrupt pending state was silently dropped")
	}
}

type removalFailureStore struct{ journalStore }

func (removalFailureStore) remove(string) error {
	return errors.New("injected journal removal failure")
}

func TestSuccessfulResumeJournalSyncs(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	j := c.store.(*journal)
	syncs := 0
	j.syncDirectory = func(dir string) error {
		syncs++
		return syncJournalDirectory(dir)
	}
	task := mustPrepare(t, c, "sandbox")
	if _, err := os.Stat(j.path(task.ID())); !os.IsNotExist(err) || syncs != 0 || !c.Pending(task.ID()) {
		t.Fatal("prepare must gate the ID without writing a journal")
	}
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if syncs != 1 {
		t.Fatalf("expected one directory sync at allocation, got %d", syncs)
	}
	if err := c.Complete(task); err != nil {
		t.Fatal(err)
	}
	if syncs != 2 {
		t.Fatalf("expected one additional directory sync at completion, got %d total", syncs)
	}
	if _, err := os.Stat(j.path(task.ID())); !os.IsNotExist(err) {
		t.Fatalf("completed journal was not removed: %v", err)
	}
}

func TestCompletedResumeNeverReplaysCleanup(t *testing.T) {
	for _, phase := range []string{"publish sync", "unlink"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			var executions, warnings atomic.Int32
			opts := Options{
				Execute:       func(context.Context, *Task) error { executions.Add(1); return nil },
				OnDriverError: func(error) { warnings.Add(1) },
			}
			c := mustCoordinator(t, dir, opts)
			task := mustAllocate(t, c, "resumed")
			j := c.store.(*journal)
			switch phase {
			case "unlink":
				c.store = removalFailureStore{c.store}
			case "publish sync":
				j.syncDirectory = func(string) error { return errors.New("publish sync failed") }
			}
			if err := c.Complete(task); err != nil {
				t.Fatal(err)
			}
			if c.Pending(task.ID()) || !task.Snapshot().Completed || warnings.Load() != 1 {
				t.Fatal("completion must clear the gate and report housekeeping failure")
			}
			if err := c.Activate(task.ID()); err == nil {
				t.Fatal("completed create was still eligible for rollback")
			}
			if _, err := task.Remember(Evidence{}); err == nil {
				t.Fatal("stale task replaced the completed record")
			}
			r, err := j.readRecord(j.path(task.ID()))
			if err != nil || !r.Completed {
				t.Fatalf("expected completed journal, got %+v, %v", r, err)
			}
			recovered := mustCoordinator(t, dir, opts)
			recovered.Tick()
			if err := recovered.Join(t.Context(), task.ID()); err != nil {
				t.Fatal(err)
			}
			if recovered.Pending(task.ID()) || executions.Load() != 0 {
				t.Fatal("recovery replayed cleanup for a successful resume")
			}
		})
	}
}

func TestDirectorySyncFailureStillBlocksAllocation(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "sandbox")
	j := c.store.(*journal)
	j.syncDirectory = func(string) error { return errors.New("injected directory fsync failure") }
	var published *publishedRecordError
	if err := task.BeginAllocation(); !errors.As(err, &published) {
		t.Fatalf("allocation must fail when the directory sync fails: %v", err)
	}
	if task.AllocationStarted() || !c.Current(task) {
		t.Fatal("failed allocation marker admitted resources or lost its owner")
	}
}

func TestCompletionWriteFailureRetainsUncommittedIntent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	c := mustCoordinator(t, dir, Options{})
	task := mustAllocate(t, c, "sandbox")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Complete(task); err == nil {
		t.Fatal("completion must not be acknowledged without durable state")
	}
	if !c.Pending("sandbox") || task.Snapshot().Completed {
		t.Fatal("failed completion write discarded the uncommitted intent")
	}
}

func TestRecoveryDataIsDurableAtAllocationAndDetachedFromCaller(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	data := []byte(`{"paused":"original"}`)
	task, err := c.Prepare("sandbox", "default", "request", data)
	if err != nil {
		t.Fatal(err)
	}
	data[2] = 'X'
	snapshot := task.Snapshot()
	snapshot.Recovery[2] = 'Y'
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	recovered := mustCoordinator(t, dir, Options{})
	if string(recovered.Task("sandbox").Snapshot().Recovery) != `{"paused":"original"}` || string(task.Snapshot().Recovery) != `{"paused":"original"}` {
		t.Fatal("original paused metadata was not durably preserved or aliases a caller buffer")
	}
}

// Gate reads must remain responsive while a journal write is stalled. The
// durable admission/commit boundary must still hold on either side of the I/O.
type blockedJournalStore struct {
	journalStore
	started chan struct{}
	release chan struct{}
}

func (s blockedJournalStore) save(r Record) error {
	close(s.started)
	<-s.release
	return s.journalStore.save(r)
}

func TestPendingReadsDoNotWaitForJournalIO(t *testing.T) {
	for _, completing := range []bool{false, true} {
		t.Run(map[bool]string{false: "begin allocation", true: "complete"}[completing], func(t *testing.T) {
			c := mustCoordinator(t, t.TempDir(), Options{})
			task := mustPrepare(t, c, "existing")
			if completing {
				if err := task.BeginAllocation(); err != nil {
					t.Fatal(err)
				}
			}
			blocked := blockedJournalStore{journalStore: c.store, started: make(chan struct{}), release: make(chan struct{})}
			c.store = blocked
			done := make(chan error, 1)
			go func() {
				if completing {
					done <- c.Complete(task)
				} else {
					done <- task.BeginAllocation()
				}
			}()
			<-blocked.started
			var once sync.Once
			unblock := func() { once.Do(func() { close(blocked.release) }) }
			defer unblock()
			read := make(chan bool, 1)
			go func() { read <- c.Pending("existing") && c.Current(task) }()
			select {
			case valid := <-read:
				if !valid {
					t.Fatal("gate changed before its journal write committed")
				}
			case <-time.After(time.Second):
				t.Fatal("gate read blocked on unrelated journal I/O")
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if completing && c.Pending("existing") {
				t.Fatal("completed task still pending")
			}
			if !completing && !task.AllocationStarted() {
				t.Fatal("allocation was not published")
			}
		})
	}
}

func TestCompletedTaskCannotOverwriteNewIntentEvidence(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	old := mustPrepare(t, c, "sandbox")
	if err := c.Complete(old); err != nil {
		t.Fatal(err)
	}
	current := mustAllocate(t, c, "sandbox")
	if _, err := old.Remember(Evidence{Identities: []Identity{{PID: 42, StartTime: 123}}}); err == nil {
		t.Fatal("stale task overwrote a new rollback intent")
	}
	recovered := mustCoordinator(t, dir, Options{}).Task("sandbox")
	if !c.Current(current) || c.Current(old) || len(recovered.Snapshot().Evidence.Identities) != 0 {
		t.Fatal("old cleanup contaminated the new task")
	}
}

func TestRetiredExecutorFailureCannotRewriteJournal(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "retired", true: "new intent"}[replacement], func(t *testing.T) {
			dir := t.TempDir()
			started, release := make(chan struct{}), make(chan struct{})
			var failures atomic.Int32
			c := mustCoordinator(t, dir, Options{
				Execute: func(context.Context, *Task) error {
					close(started)
					<-release
					return errors.New("late cleanup failure")
				},
				OnFailure: func(Record, error) { failures.Add(1) },
			})
			old := mustPrepare(t, c, "sandbox")
			if err := old.BeginAllocation(); err != nil {
				t.Fatal(err)
			}
			c = mustCoordinator(t, dir, c.opts)
			old = c.Task("sandbox")
			done := c.start(old, true)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(func() { unblock(); <-done })
			<-started
			if err := c.Complete(old); err != nil {
				t.Fatal(err)
			}
			if replacement {
				next, err := c.Prepare("sandbox", "new-namespace", "new-request", nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := next.BeginAllocation(); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			<-done
			if failures.Load() != 0 || old.Snapshot().Failures != 0 {
				t.Fatal("retired executor reported a current cleanup failure")
			}
			recovered := mustCoordinator(t, dir, Options{}).Task("sandbox")
			if !replacement {
				if recovered != nil {
					t.Fatal("retired executor recreated its journal")
				}
			} else {
				if recovered == nil {
					t.Fatal("retired executor overwrote the new intent with completed state")
				}
				r := recovered.Snapshot()
				if r.RequestID != "new-request" || r.Namespace != "new-namespace" || r.Failures != 0 || r.LastError != "" {
					t.Fatalf("retired executor corrupted new intent: %+v", r)
				}
			}
		})
	}
}

type perIDBlockingJournal struct {
	journalStore
	started chan struct{}
	release chan struct{}
}

func (s perIDBlockingJournal) save(r Record) error {
	if r.ID == "slow" {
		close(s.started)
		<-s.release
	}
	return s.journalStore.save(r)
}

func TestUnrelatedJournalWritesDoNotSerialize(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	blocked := perIDBlockingJournal{c.store, make(chan struct{}), make(chan struct{})}
	c.store = blocked
	slowDone := make(chan error, 1)
	slow := mustPrepare(t, c, "slow")
	go func() { slowDone <- slow.BeginAllocation() }()
	var once sync.Once
	unblock := func() { once.Do(func() { close(blocked.release) }) }
	t.Cleanup(func() { unblock(); <-slowDone })
	<-blocked.started
	fastDone := make(chan error, 1)
	go func() {
		task, err := c.Prepare("fast", "default", "fast", nil)
		if err == nil {
			err = task.BeginAllocation()
		}
		if err == nil {
			err = c.Complete(task)
		}
		fastDone <- err
	}()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		unblock()
		<-fastDone
		t.Fatal("unrelated journal I/O held the global index lock")
	}
}

func TestRecoveredCreateOnlyDestroysAfterAllocationStarted(t *testing.T) {
	for _, phase := range []string{"prepared", "legacy prepared", "allocating"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			c := mustCoordinator(t, dir, Options{})
			task := mustPrepare(t, c, "sandbox")
			switch phase {
			case "legacy prepared":
				// Older Cubelets persisted the intent before acquiring the limiter.
				if err := c.store.save(task.Snapshot()); err != nil {
					t.Fatal(err)
				}
			case "allocating":
				if err := task.BeginAllocation(); err != nil {
					t.Fatal(err)
				}
			}
			var calls int
			recovered := mustCoordinator(t, dir, Options{Execute: func(context.Context, *Task) error { calls++; return nil }})
			if recovered.Pending("sandbox") != (phase != "prepared") {
				t.Fatal("allocation marker changed across restart")
			}
			if err := recovered.Join(t.Context(), "sandbox"); err != nil {
				t.Fatal(err)
			}
			want := 0
			if phase == "allocating" {
				want = 1
			}
			if calls != want || recovered.Pending("sandbox") {
				t.Fatalf("cleanup calls=%d want=%d", calls, want)
			}
		})
	}
}

func TestDeleteCannotRetirePreparingResume(t *testing.T) {
	for _, allocated := range []bool{false, true} {
		t.Run(map[bool]string{false: "before allocation", true: "after allocation"}[allocated], func(t *testing.T) {
			var calls atomic.Int32
			c := mustCoordinator(t, t.TempDir(), Options{Execute: func(context.Context, *Task) error {
				calls.Add(1)
				return nil
			}})
			task := mustPrepare(t, c, "sandbox")
			if allocated {
				if err := task.BeginAllocation(); err != nil {
					t.Fatal(err)
				}
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if err := c.Join(t.Context(), "sandbox"); !IsDeferred(err) {
						t.Errorf("DELETE of Preparing task = %v", err)
					}
				})
			}
			if !allocated {
				wg.Go(func() {
					if err := task.BeginAllocation(); err != nil {
						t.Errorf("allocation racing DELETE: %v", err)
					}
				})
			}
			wg.Wait()
			if calls.Load() != 0 || !c.Current(task) || task.Snapshot().Completed {
				t.Fatal("DELETE ran cleanup or retired a live create intent")
			}
			if err := task.BeginAllocation(); err != nil {
				t.Fatalf("DELETE invalidated the create's allocation marker: %v", err)
			}
			if _, err := task.Remember(Evidence{Identities: []Identity{{PID: 42, StartTime: 7}}}); err != nil {
				t.Fatalf("DELETE invalidated runtime evidence ownership: %v", err)
			}
			if err := c.Activate("sandbox"); err != nil {
				t.Fatal(err)
			}
			if err := c.Join(t.Context(), "sandbox"); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 || c.Pending("sandbox") {
				t.Fatal("activated cleanup was not completed exactly once")
			}
		})
	}
}

func TestAllocationCannotBeginAfterCleanupActivation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c := mustCoordinator(t, t.TempDir(), Options{Execute: func(context.Context, *Task) error {
		close(started)
		<-release
		return nil
	}})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if err := c.Activate("sandbox"); err != nil {
		t.Fatal(err)
	}
	<-started
	defer func() {
		close(release)
		if err := c.Join(t.Context(), "sandbox"); err != nil {
			t.Error(err)
		}
	}()
	if err := task.BeginAllocation(); err == nil {
		t.Fatal("cleanup allowed a new allocation to change its snapshot")
	}
}

func TestPreparingDeleteDoesNotWaitForAllocationJournalIO(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "sandbox")
	blocked := blockedJournalStore{journalStore: c.store, started: make(chan struct{}), release: make(chan struct{})}
	c.store = blocked
	allocationDone := make(chan error, 1)
	go func() { allocationDone <- task.BeginAllocation() }()
	<-blocked.started
	joined := make(chan error, 1)
	go func() { joined <- c.Join(t.Context(), "sandbox") }()
	var joinErr error
	timedOut := false
	select {
	case joinErr = <-joined:
	case <-time.After(time.Second):
		timedOut = true
	}
	close(blocked.release)
	if err := <-allocationDone; err != nil {
		t.Fatal(err)
	}
	if timedOut {
		<-joined
		t.Fatal("DELETE waited for a Preparing task's journal write")
	}
	if !IsDeferred(joinErr) || !c.Current(task) {
		t.Fatalf("DELETE took over a Preparing task: %v", joinErr)
	}
	c.store = blocked.journalStore
	if err := c.Complete(task); err != nil {
		t.Fatal(err)
	}
}

func TestJournalRecreatesRemovedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	c := mustCoordinator(t, dir, Options{})
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	mustAllocate(t, c, "sandbox")
	if !mustCoordinator(t, dir, Options{}).Pending("sandbox") {
		t.Fatal("recreated journal was not durable")
	}
}

func TestQuarantinedJournalKeepsGateWithoutBlockingHealthyTasks(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	mustAllocate(t, c, "healthy")
	j := c.store.(*journal)
	if err := os.WriteFile(j.path("broken"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c = mustCoordinator(t, dir, Options{QuarantineCorrupt: true})
		if !c.Pending("broken") || !c.Quarantined("broken") || c.QuarantinedCount() != 1 {
			t.Fatal("quarantine lost its safety gate")
		}
		if _, err := c.Prepare("broken", "default", "retry", nil); err == nil {
			t.Fatal("corrupt intent admitted a new create")
		}
		if err := c.Join(t.Context(), "broken"); err == nil {
			t.Fatal("DELETE bypassed quarantined evidence")
		}
		if c.Task("healthy") == nil {
			t.Fatal("healthy pending task was discarded")
		}
	}
	if err := c.Join(t.Context(), "healthy"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare("unrelated", "default", "new", nil); err != nil {
		t.Fatal(err)
	}
}

func TestUnidentifiedQuarantineDoesNotGateNode(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	mustAllocate(t, c, "healthy")
	for _, name := range []string{"invalid.json", "also-invalid.json.corrupt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		var alerts int
		c = mustCoordinator(t, dir, Options{QuarantineCorrupt: true, OnDriverError: func(error) { alerts++ }})
		if c.QuarantinedCount() != 0 || alerts != 2 {
			t.Fatalf("count=%d alerts=%d", c.QuarantinedCount(), alerts)
		}
		for _, id := range []string{"healthy", "unrelated"} {
			if c.Quarantined(id) || c.Cleaning(id) && id == "unrelated" {
				t.Fatalf("unrecognized file gated %s", id)
			}
		}
		if c.Task("healthy") == nil {
			t.Fatal("healthy recovery discarded")
		}
		for _, name := range []string{"invalid.json", "also-invalid.json.corrupt"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Fatalf("unrecognized file was moved: %s: %v", name, err)
			}
		}
	}
	if err := c.Join(t.Context(), "healthy"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare("unrelated", "default", "new", nil); err != nil {
		t.Fatal(err)
	}
}

func TestMismatchedJournalOnlyGatesFilenameOwner(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	mustAllocate(t, c, "healthy")
	j := c.store.(*journal)
	data, err := json.Marshal(Record{Version: 1, ID: "healthy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j.path("broken"), data, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c = mustCoordinator(t, dir, Options{QuarantineCorrupt: true})
		if !c.Quarantined("broken") || c.Quarantined("healthy") || c.Task("healthy") == nil || c.QuarantinedCount() != 1 {
			t.Fatal("embedded ID influenced quarantine ownership")
		}
		if _, err := os.Stat(j.path("healthy") + ".corrupt"); !os.IsNotExist(err) {
			t.Fatal("created a gate from untrusted ID")
		}
	}
	if err := c.Join(t.Context(), "healthy"); err != nil {
		t.Fatal(err)
	}
}

func TestRememberMergesIdentityWithoutDuplicatingReapable(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "sandbox")
	first := Evidence{Identities: []Identity{{PID: 7, StartTime: 9}}}
	if _, err := task.Remember(first); err != nil {
		t.Fatal(err)
	}
	second := Evidence{Identities: []Identity{{PID: 7, StartTime: 9, Reapable: true}}}
	merged, err := task.Remember(second)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Identities) != 1 || !merged.Identities[0].Reapable {
		t.Fatalf("merged = %+v", merged.Identities)
	}
}

func TestJoinedRealErrorStillConsumesFailureBudget(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{FastAttempts: 1, Execute: func(context.Context, *Task) error {
		return errors.Join(Defer(errors.New("lock busy")), errors.New("storage failed"))
	}})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, c.store.(*journal).dir, c.opts)
	task = c.Task("sandbox")
	if err := c.Join(t.Context(), "sandbox"); err == nil {
		t.Fatal("joined real failure was ignored")
	}
	if task.Snapshot().Failures != 1 {
		t.Fatalf("failures=%d", task.Snapshot().Failures)
	}
}

func TestCorruptJournalUsesStableQuarantineName(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	j := c.store.(*journal)
	path := j.path("broken")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c = mustCoordinator(t, dir, Options{QuarantineCorrupt: true})
		if !c.Quarantined("broken") {
			t.Fatal("quarantine gate was lost")
		}
		if _, err := os.Stat(path + ".corrupt"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("canonical corrupt record remains")
		}
		if _, err := c.Prepare("broken", "default", "request", nil); err == nil {
			t.Fatal("quarantined ID admitted a second record")
		}
	}
}

func TestDeleteDeadlineDuringCleanupJournalWrite(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, dir, Options{})
	blocked := blockedJournalStore{journalStore: c.store, started: make(chan struct{}), release: make(chan struct{})}
	c.store = blocked
	done := c.start(c.Task("sandbox"), true)
	<-blocked.started
	defer func() { close(blocked.release); <-done }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	joined := make(chan error, 1)
	go func() {
		err := c.Join(ctx, "sandbox")
		c.Task("sandbox").RetryStatus()
		joined <- err
	}()
	select {
	case err := <-joined:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("join: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("DELETE blocked on completion journal I/O past the deadline")
	}
}
