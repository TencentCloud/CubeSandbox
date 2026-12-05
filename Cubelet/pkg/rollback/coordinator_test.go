// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package rollback

import (
	"context"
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
	task, err := c.Prepare(id, "default", "request")
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestJournalRecoversCreateIntentAndRuntimeEvidence(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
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
	task := mustPrepare(t, c, "sandbox")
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
	if _, err := c.Prepare("new", "default", "request"); err == nil {
		t.Fatal("must not allocate resources without a durable intent")
	}
	if c.Pending("new") {
		t.Fatal("failed admission published a task")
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
	mustPrepare(t, c, "sandbox")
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

func TestRetryDriverSurvivesPanickingIteration(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	panics := make(chan error, 1)
	executed := make(chan struct{}, 1)
	c := mustCoordinator(t, t.TempDir(), Options{
		Context: ctx, Interval: time.Millisecond,
		OnDriverError: func(err error) {
			select {
			case panics <- err:
			default:
			}
		},
		Execute: func(context.Context, *Task) error { executed <- struct{}{}; return nil },
	})
	// Inject a faulty iteration, without involving the unrelated DeadGC loop.
	c.tasks["broken iteration"] = nil
	driverDone := make(chan struct{})
	var task *Task
	go func() {
		defer close(driverDone)
		c.Run()
	}()
	t.Cleanup(func() {
		cancel()
		<-driverDone
		// Execute signals before Complete persists and removes the journal.
		// Stop scheduling, then join any active attempt before TempDir cleanup.
		if task != nil {
			task.mu.Lock()
			done := task.done
			task.mu.Unlock()
			if done != nil {
				<-done
			}
		}
	})
	select {
	case <-panics:
	case <-time.After(time.Second):
		t.Fatal("driver did not recover")
	}
	c.mu.Lock()
	delete(c.tasks, "broken iteration")
	c.mu.Unlock()
	task = mustPrepare(t, c, "sandbox")
	task.mu.Lock()
	task.record.Preparing = false
	task.mu.Unlock()
	select {
	case <-executed:
	case <-time.After(time.Second):
		t.Fatal("driver stopped after panic")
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
	if err := os.WriteFile(filepath.Join(dir, "corrupt.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir, Options{Execute: func(context.Context, *Task) error { return nil }}); err == nil {
		t.Fatal("corrupt pending state was silently dropped")
	}
}

// Simulate both unlink failure (record remains) and directory-fsync failure
// after unlink. The completion record itself still uses the real journal.
type removalFailureStore struct {
	journalStore
	removeFirst bool
}

func (s removalFailureStore) remove(id string) error {
	if s.removeFirst {
		if err := s.journalStore.remove(id); err != nil {
			return err
		}
	}
	return errors.New("injected journal removal failure")
}

func TestCompletedResumeRemovalFailureNeverReplaysCleanup(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unlink", true: "directory fsync"}[removed], func(t *testing.T) {
			dir := t.TempDir()
			var executions atomic.Int32
			var warnings atomic.Int32
			opts := Options{
				Execute:       func(context.Context, *Task) error { executions.Add(1); return nil },
				OnDriverError: func(error) { warnings.Add(1) },
			}
			c := mustCoordinator(t, dir, opts)
			task := mustPrepare(t, c, "resumed")
			c.store = removalFailureStore{journalStore: c.store, removeFirst: removed}
			if err := c.Complete(task); err != nil {
				t.Fatalf("successful resume must not become a create failure: %v", err)
			}
			if c.Pending("resumed") || !task.Snapshot().Completed || warnings.Load() != 1 {
				t.Fatal("completion must clear the gate and report housekeeping failure")
			}
			if err := c.Activate("resumed"); err == nil {
				t.Fatal("completed create was still eligible for rollback")
			}
			_, records, err := openJournal(dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !removed && (len(records) != 1 || !records[0].Completed) {
				t.Fatalf("remaining record must durably mark completion: %+v", records)
			}
			recovered := mustCoordinator(t, dir, opts)
			recovered.Tick()
			if err := recovered.Join(t.Context(), "resumed"); err != nil {
				t.Fatal(err)
			}
			if recovered.Pending("resumed") || executions.Load() != 0 {
				t.Fatal("recovery replayed cleanup for a successful resume")
			}
		})
	}
}

func TestCompletionWriteFailureRetainsUncommittedIntent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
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

func TestRecoveryDataIsDurableBeforeCreateAndDetachedFromCaller(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	data := []byte(`{"paused":"original"}`)
	task, err := c.PrepareWithRecovery("sandbox", "default", "request", data)
	if err != nil {
		t.Fatal(err)
	}
	data[2] = 'X'
	snapshot := task.Snapshot()
	snapshot.Recovery[2] = 'Y'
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
		t.Run(map[bool]string{false: "prepare", true: "complete"}[completing], func(t *testing.T) {
			c := mustCoordinator(t, t.TempDir(), Options{})
			task := mustPrepare(t, c, "existing")
			blocked := blockedJournalStore{journalStore: c.store, started: make(chan struct{}), release: make(chan struct{})}
			c.store = blocked
			done := make(chan error, 1)
			go func() {
				if completing {
					done <- c.Complete(task)
				} else {
					_, err := c.Prepare("new", "default", "request")
					done <- err
				}
			}()
			<-blocked.started
			var once sync.Once
			unblock := func() { once.Do(func() { close(blocked.release) }) }
			defer unblock()
			read := make(chan bool, 1)
			go func() { read <- c.Pending("existing") && !c.Pending("new") && c.Current(task) }()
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
			if !completing && !c.Pending("new") {
				t.Fatal("durable prepare was not published")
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
	current := mustPrepare(t, c, "sandbox")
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
			done := c.start(old, true)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(func() { unblock(); <-done })
			<-started
			if err := c.Complete(old); err != nil {
				t.Fatal(err)
			}
			if replacement {
				if _, err := c.Prepare("sandbox", "new-namespace", "new-request"); err != nil {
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
	go func() { _, err := c.Prepare("slow", "default", "slow"); slowDone <- err }()
	var once sync.Once
	unblock := func() { once.Do(func() { close(blocked.release) }) }
	t.Cleanup(func() { unblock(); <-slowDone })
	<-blocked.started
	fastDone := make(chan error, 1)
	go func() {
		task, err := c.Prepare("fast", "default", "fast")
		if err == nil {
			_, err = task.Remember(Evidence{})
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
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "untouched", true: "allocating"}[started], func(t *testing.T) {
			dir := t.TempDir()
			c := mustCoordinator(t, dir, Options{})
			task, err := c.PrepareCreate("sandbox", "default", "request", nil)
			if err != nil {
				t.Fatal(err)
			}
			if started {
				if err := task.BeginAllocation(); err != nil {
					t.Fatal(err)
				}
			}
			var calls int
			recovered := mustCoordinator(t, dir, Options{Execute: func(context.Context, *Task) error { calls++; return nil }})
			if err := recovered.Join(t.Context(), "sandbox"); err != nil {
				t.Fatal(err)
			}
			want := 0
			if started {
				want = 1
			}
			if calls != want || recovered.Pending("sandbox") {
				t.Fatalf("cleanup calls=%d want=%d", calls, want)
			}
		})
	}
}

func TestJournalRecreatesRemovedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	c := mustCoordinator(t, dir, Options{})
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare("sandbox", "default", "request"); err != nil {
		t.Fatal(err)
	}
	if !mustCoordinator(t, dir, Options{}).Pending("sandbox") {
		t.Fatal("recreated journal was not durable")
	}
}

func TestQuarantinedJournalKeepsGateWithoutBlockingHealthyTasks(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	mustPrepare(t, c, "broken")
	mustPrepare(t, c, "healthy")
	j := c.store.(*journal)
	if err := os.WriteFile(j.path("broken"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c = mustCoordinator(t, dir, Options{QuarantineCorrupt: true})
		if !c.Pending("broken") || !c.Quarantined("broken") || c.QuarantinedCount() != 1 {
			t.Fatal("quarantine lost its safety gate")
		}
		if _, err := c.Prepare("broken", "default", "retry"); err == nil {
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
	if _, err := c.Prepare("unrelated", "default", "new"); err != nil {
		t.Fatal(err)
	}
}
