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

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

var testStores sync.Map // dir -> *utils.CubeStore

func storeForDir(t *testing.T, dir string) *utils.CubeStore {
	t.Helper()
	if v, ok := testStores.Load(dir); ok {
		return v.(*utils.CubeStore)
	}
	db, err := utils.NewCubeStore(filepath.Join(dir, "meta.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	actual, loaded := testStores.LoadOrStore(dir, db)
	if loaded {
		_ = db.Close()
		return actual.(*utils.CubeStore)
	}
	t.Cleanup(func() {
		if cur, ok := testStores.LoadAndDelete(dir); ok && cur.(*utils.CubeStore) == db {
			_ = db.Close()
		}
	})
	return db
}

func mustCoordinator(t *testing.T, dir string, opts Options) *Coordinator {
	t.Helper()
	if opts.Execute == nil {
		opts.Execute = func(context.Context, *Task) error { return nil }
	}
	db := storeForDir(t, dir)
	c, err := New(NewBoltStore(db), opts)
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
	cause := &os.PathError{Op: "write", Path: "/private/rollback/task", Err: os.ErrPermission}
	err := persistErr(cause)
	if err.Error() != "failed to persist resume rollback state" || !errors.Is(err, cause) {
		t.Fatalf("persistence error lost its stable message or diagnostic cause: %v", err)
	}
}

func TestPrepareIsMemoryOnlyAndBeginAllocationPersists(t *testing.T) {
	dir := t.TempDir()
	db := storeForDir(t, dir)
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")

	store := NewBoltStore(db)
	loaded, _, err := store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 0 {
		t.Fatalf("Prepare wrote intent: %+v", loaded)
	}
	if !c.Pending("sandbox") || task.AllocationStarted() {
		t.Fatal("prepared task must be pending in memory without allocation")
	}
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	loaded, _, err = store.LoadAll()
	if err != nil || len(loaded) != 1 || loaded[0].ID != "sandbox" {
		t.Fatalf("BeginAllocation did not persist: %+v, %v", loaded, err)
	}
}

func TestRecoverPersistedIntentAndEvidence(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	intent := time.Time{}
	e := Evidence{
		Identities:  []Identity{{PID: 42, StartTime: 123}},
		Unresolved:  []Candidate{{PID: 43, Source: "bundle", Trusted: true, Identity: &Identity{PID: 43, StartTime: 456}}},
		SpawnIntent: &intent,
	}
	if _, err := task.Remember(e); err != nil {
		t.Fatal(err)
	}
	recovered := mustCoordinator(t, dir, Options{})
	loaded := recovered.Task("sandbox")
	if loaded == nil {
		t.Fatal("persisted intent was lost")
	}
	r := loaded.Snapshot()
	if !loaded.AllocationStarted() || !reflect.DeepEqual(e, r.Evidence) {
		t.Fatalf("recovered record = %+v", r)
	}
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
		t.Fatal("successful cleanup left a persisted intent")
	}
}

func TestStoreFailurePreventsAllocationAndKeepsEvidence(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
	base := c.store
	failing := &faultStore{Store: base, saveErr: errors.New("backend unavailable")}
	c.store = failing
	var persistFailure *PersistError
	if err := task.BeginAllocation(); !errors.As(err, &persistFailure) {
		t.Fatalf("allocation must fail when intent cannot be saved: %v", err)
	}
	if task.AllocationStarted() || !c.Current(task) || !c.Pending("sandbox") {
		t.Fatal("failed allocation admitted resources or lost ownership")
	}
	c.store = base
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c.store = failing
	e := Evidence{Identities: []Identity{{PID: 42, StartTime: 123}}}
	if _, err := task.Remember(e); err == nil {
		t.Fatal("teardown must fail if evidence cannot be persisted")
	}
	if len(task.Snapshot().Evidence.Identities) != 1 {
		t.Fatal("in-memory safety evidence was discarded")
	}
}

func TestTransientSchedulingDoesNotConsumeBudgetAndDeleteBypassesDelay(t *testing.T) {
	dir := t.TempDir()
	var mode atomic.Int32
	var calls atomic.Int32
	c := mustCoordinator(t, dir, Options{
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
	c = mustCoordinator(t, dir, c.opts)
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
		t.Fatal("normal driver ignored backoff delay")
	}
	mode.Store(2)
	if err := c.Join(t.Context(), "sandbox"); err != nil {
		t.Fatal(err)
	}
	if c.Pending("sandbox") {
		t.Fatal("explicit DELETE did not retry pending cleanup")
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

func TestExecutorPanicKeepsTaskAndAllowsRetry(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	c := mustCoordinator(t, dir, Options{Execute: func(context.Context, *Task) error {
		if calls.Add(1) == 1 {
			panic("broken cleanup")
		}
		return nil
	}})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, dir, c.opts)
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

type countingStore struct {
	Store
	saves, removes int
}

func (s *countingStore) Save(r Record) error {
	s.saves++
	return s.Store.Save(r)
}

func (s *countingStore) Remove(id string) error {
	s.removes++
	return s.Store.Remove(id)
}

func TestCompleteRemovesIntentAndRetiresTask(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	store := &countingStore{Store: c.store}
	c.store = store
	task := mustPrepare(t, c, "resumed")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if err := c.Complete(task); err != nil {
		t.Fatal(err)
	}
	if store.saves != 1 || store.removes != 1 {
		t.Fatalf("successful resume: saves=%d removes=%d", store.saves, store.removes)
	}
	if c.Pending(task.ID()) {
		t.Fatal("completion left the gate closed")
	}
	if _, err := task.Remember(Evidence{}); err == nil {
		t.Fatal("stale task mutated a retired intent")
	}
	if mustCoordinator(t, dir, Options{}).Pending(task.ID()) {
		t.Fatal("completion left a persisted intent")
	}
}

func TestCompleteUntouchedTaskDoesNotWriteStore(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "untouched")
	base := c.store
	c.store = &faultStore{Store: base, removeErr: errors.New("must not be called")}
	if err := c.Complete(task); err != nil {
		t.Fatal(err)
	}
	if c.Pending("untouched") {
		t.Fatal("untouched task remained pending")
	}
}

func TestCompletionFailureKeepsUncommittedIntent(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	base := c.store
	c.store = &faultStore{Store: base, removeErr: errors.New("remove failed")}
	if err := c.Complete(task); err == nil {
		t.Fatal("completion must not be acknowledged without removing its intent")
	}
	if !c.Pending("sandbox") {
		t.Fatal("failed completion discarded the intent")
	}
	recovered := mustCoordinator(t, dir, Options{}).Task("sandbox")
	if recovered == nil || recovered.Snapshot().Cleaned {
		t.Fatal("an uncommitted resume still requires rollback on restart")
	}
	c.store = base
	if err := c.Complete(task); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryDataIsPersistedAndDetachedFromCaller(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	data := []byte(`{"paused":"original"}`)
	task, err := c.Prepare("sandbox", "default", "request", data)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	data[2] = 'X'
	snapshot := task.Snapshot()
	snapshot.Recovery[2] = 'Y'
	recovered := mustCoordinator(t, dir, Options{})
	if string(recovered.Task("sandbox").Snapshot().Recovery) != `{"paused":"original"}` ||
		string(task.Snapshot().Recovery) != `{"paused":"original"}` {
		t.Fatal("paused metadata was not durably preserved or aliases an input buffer")
	}
}

type blockingRemoveStore struct {
	Store
	started chan struct{}
	release chan struct{}
}

func (s blockingRemoveStore) Remove(id string) error {
	close(s.started)
	<-s.release
	return s.Store.Remove(id)
}

func TestGateReadsDoNotWaitForStoreIO(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "existing")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	blocked := blockingRemoveStore{Store: c.store, started: make(chan struct{}), release: make(chan struct{})}
	c.store = blocked
	done := make(chan error, 1)
	go func() { done <- c.Complete(task) }()
	<-blocked.started
	var once sync.Once
	unblock := func() { once.Do(func() { close(blocked.release) }) }
	defer unblock()
	read := make(chan bool, 1)
	go func() { read <- c.Pending("existing") && c.Current(task) }()
	select {
	case valid := <-read:
		if !valid {
			t.Fatal("gate changed before completion committed")
		}
	case <-time.After(time.Second):
		t.Fatal("gate read blocked on unrelated store I/O")
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.Pending("existing") {
		t.Fatal("completed task still pending")
	}
}

func TestCompletedTaskCannotOverwriteNewIntentEvidence(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	old := mustPrepare(t, c, "sandbox")
	if err := old.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if err := c.Complete(old); err != nil {
		t.Fatal(err)
	}
	current := mustPrepare(t, c, "sandbox")
	if err := current.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Remember(Evidence{Identities: []Identity{{PID: 42, StartTime: 123}}}); err == nil {
		t.Fatal("stale task overwrote a new rollback intent")
	}
	recovered := mustCoordinator(t, dir, Options{}).Task("sandbox")
	if !c.Current(current) || c.Current(old) || len(recovered.Snapshot().Evidence.Identities) != 0 {
		t.Fatal("old cleanup contaminated the new task")
	}
}

func TestRetiredExecutorFailureCannotRewriteNewIntent(t *testing.T) {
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
					t.Fatal("retired executor recreated its intent")
				}
			} else {
				if recovered == nil {
					t.Fatal("retired executor removed the new intent")
				}
				r := recovered.Snapshot()
				if r.RequestID != "new-request" || r.Namespace != "new-namespace" || r.Failures != 0 || r.LastError != "" {
					t.Fatalf("retired executor corrupted new intent: %+v", r)
				}
			}
		})
	}
}

func TestRecoveredCreateOnlyDestroysAfterAllocationStarted(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "untouched", true: "allocating"}[started], func(t *testing.T) {
			dir := t.TempDir()
			c := mustCoordinator(t, dir, Options{})
			task := mustPrepare(t, c, "sandbox")
			if started {
				if err := task.BeginAllocation(); err != nil {
					t.Fatal(err)
				}
			}
			var calls int
			recovered := mustCoordinator(t, dir, Options{Execute: func(context.Context, *Task) error { calls++; return nil }})
			if (recovered.Task("sandbox") != nil) != started {
				t.Fatalf("recovered presence=%v want=%v", recovered.Task("sandbox") != nil, started)
			}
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
			if calls.Load() != 0 || !c.Current(task) {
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

func TestRetryAfterActivateCannotReopenAllocation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c := mustCoordinator(t, t.TempDir(), Options{Execute: func(ctx context.Context, _ *Task) error {
		select {
		case <-started:
		default:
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
	if task.Preparing() {
		t.Fatal("activated task still reports preparing")
	}
	close(release)
	if err := c.Join(t.Context(), "sandbox"); err != nil {
		t.Fatal(err)
	}
}

func TestRememberMergesIdentityWithoutDuplicatingReapable(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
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
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{FastAttempts: 1, Execute: func(context.Context, *Task) error {
		return errors.Join(Defer(errors.New("lock busy")), errors.New("storage failed"))
	}})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, dir, c.opts)
	task = c.Task("sandbox")
	if err := c.Join(t.Context(), "sandbox"); err == nil {
		t.Fatal("joined real failure was ignored")
	}
	if task.Snapshot().Failures != 1 {
		t.Fatalf("failures=%d", task.Snapshot().Failures)
	}
}

type faultStore struct {
	Store
	saveErr   error
	removeErr error
	loadErr   error
}

func (s *faultStore) Save(r Record) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.Store.Save(r)
}

func (s *faultStore) Remove(id string) error {
	if s.removeErr != nil {
		return s.removeErr
	}
	return s.Store.Remove(id)
}

func (s *faultStore) LoadAll() ([]Record, map[string]struct{}, error) {
	if s.loadErr != nil {
		return nil, nil, s.loadErr
	}
	return s.Store.LoadAll()
}

func TestLoadFailureFailsNew(t *testing.T) {
	db := storeForDir(t, t.TempDir())
	_, err := New(&faultStore{Store: NewBoltStore(db), loadErr: errors.New("bad store")}, Options{
		Execute: func(context.Context, *Task) error { return nil },
	})
	if err == nil {
		t.Fatal("New ignored a store load failure")
	}
}

func TestBoltStoreRoundTripAndInvalidRecord(t *testing.T) {
	base := filepath.Join(t.TempDir(), "db")
	db, err := utils.NewCubeStoreExt(base, "meta.db", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := NewBoltStore(db)
	r := Record{Version: 1, ID: "sandbox", Namespace: "default", RequestID: "req", Recovery: json.RawMessage(`{"k":"v"}`)}
	if err := store.Save(r); err != nil {
		t.Fatal(err)
	}
	invalid := map[string][]byte{
		"corrupt":        []byte("{"),
		"empty-id":       []byte(`{"version":1}`),
		"mismatch":       []byte(`{"version":1,"sandbox_id":"other"}`),
		"bad-identity":   []byte(`{"version":1,"sandbox_id":"bad-identity","evidence":{"identities":[{"pid":1,"start_time":1}]}}`),
		"bad-unresolved": []byte(`{"version":1,"sandbox_id":"bad-unresolved","evidence":{"unresolved":[{"pid":100,"trusted":true,"identity":{"pid":999,"start_time":1}}]}}`),
	}
	for key, raw := range invalid {
		if err := db.Set(IntentBucket, key, raw); err != nil {
			t.Fatal(err)
		}
	}
	loaded, _, err := store.LoadAll()
	if err != nil || len(loaded) != 1 || loaded[0].ID != "sandbox" || string(loaded[0].Recovery) != `{"k":"v"}` {
		t.Fatalf("loaded=%+v err=%v", loaded, err)
	}

	// Reopen the physical 10-shard bbolt files to model a Cubelet restart.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := utils.NewCubeStoreExt(base, "meta.db", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	store = NewBoltStore(reopened)
	loaded, _, err = store.LoadAll()
	if err != nil || len(loaded) != 1 || loaded[0].ID != "sandbox" || string(loaded[0].Recovery) != `{"k":"v"}` {
		t.Fatalf("loaded after reopen=%+v err=%v", loaded, err)
	}
	var pending int
	opts := Options{
		Execute:   func(context.Context, *Task) error { return errors.New("invalid intents must not run") },
		OnPending: func(n int) { pending = n },
	}
	c, err := New(store, opts)
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 || c.QuarantinedCount() != len(invalid) {
		t.Fatalf("pending=%d quarantined=%d", pending, c.QuarantinedCount())
	}
	// The mismatched embedded ID must never gate a healthy sandbox.
	healthy := mustPrepare(t, c, "other")
	if err := healthy.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if err := c.Complete(healthy); err != nil {
		t.Fatal(err)
	}
	for key, raw := range invalid {
		if !c.Pending(key) || !c.Cleaning(key) || c.Task(key) != nil {
			t.Fatalf("%q must be gated without scheduling cleanup", key)
		}
		if _, err := c.Prepare(key, "default", "retry", nil); err == nil {
			t.Fatalf("admitted quarantined ID %q", key)
		}
		if err := c.Join(t.Context(), key); err == nil {
			t.Fatalf("DELETE bypassed quarantine for %q", key)
		}
		if got, err := reopened.Get(IntentBucket, key); err != nil || !reflect.DeepEqual(got, raw) {
			t.Fatalf("quarantined record %q changed: %s, %v", key, got, err)
		}
		if err := reopened.Delete(IntentBucket, key); err != nil {
			t.Fatal(err)
		}
	}
	// An operator repair takes effect on the next startup.
	if c.QuarantinedCount() != len(invalid) {
		t.Fatal("the running coordinator unexpectedly dropped quarantine")
	}
	reloaded, err := New(store, opts)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.QuarantinedCount() != 0 || pending != 1 {
		t.Fatalf("after repair: pending=%d quarantined=%d", pending, reloaded.QuarantinedCount())
	}
	badRecords := []Record{
		{},
		{Version: 1, ID: "../evil"},
		{Version: 1, ID: "bad-pid", Evidence: Evidence{Identities: []Identity{{PID: 1, StartTime: 1}}}},
		{Version: 1, ID: "bad-unresolved", Evidence: Evidence{Unresolved: []Candidate{{PID: 100, Identity: &Identity{PID: 999, StartTime: 1}}}}},
	}
	for _, rec := range badRecords {
		if err := store.Save(rec); err == nil {
			t.Fatalf("Save accepted invalid record %+v", rec)
		}
	}
	if err := store.Remove("missing"); err != nil {
		t.Fatalf("removing a missing intent must be idempotent: %v", err)
	}
	if err := store.Remove("sandbox"); err != nil {
		t.Fatal(err)
	}
	loaded, _, err = store.LoadAll()
	if err != nil || len(loaded) != 0 {
		t.Fatalf("remove left records: %+v, %v", loaded, err)
	}
}

func TestCleanupSuccessRetryOnlyRemovesIntent(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry", true: "reopen"}[restart], func(t *testing.T) {
			dir := t.TempDir()
			var executes atomic.Int32
			opts := Options{Execute: func(context.Context, *Task) error {
				executes.Add(1)
				return nil
			}}
			open := func() (*Coordinator, *utils.CubeStore) {
				t.Helper()
				db, err := utils.NewCubeStoreExt(dir, "meta.db", 10, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				c, err := New(NewBoltStore(db), opts)
				if err != nil {
					t.Fatal(err)
				}
				return c, db
			}
			c, db := open()
			task := mustPrepare(t, c, "sandbox")
			if err := task.BeginAllocation(); err != nil {
				t.Fatal(err)
			}
			// Hold the removal failure until the first Join has returned,
			// even if the background worker finishes before Join starts.
			base := c.store
			c.store = &faultStore{Store: base, removeErr: errors.New("remove failed")}
			if err := c.Activate(task.ID()); err != nil {
				t.Fatal(err)
			}
			if err := c.Join(t.Context(), task.ID()); err == nil || !c.Pending(task.ID()) || executes.Load() != 1 {
				t.Fatalf("expected pending removal after one cleanup: calls=%d err=%v", executes.Load(), err)
			}
			if restart {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				c, _ = open()
			} else {
				c.store = base
			}
			if !c.Cleaning(task.ID()) {
				t.Fatal("intent lost before removal")
			}
			c.store = &faultStore{Store: c.store, saveErr: errors.New("retry must only remove")}
			if err := c.Join(t.Context(), task.ID()); err != nil {
				t.Fatal(err)
			}
			if executes.Load() != 1 || c.Pending(task.ID()) {
				t.Fatalf("calls=%d pending=%v", executes.Load(), c.Pending(task.ID()))
			}
		})
	}
}

func TestFailedCleanupMarkerDoesNotBlockRemoval(t *testing.T) {
	dir := t.TempDir()
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, dir, Options{OnFailure: func(Record, error) {
		t.Error("successful removal must not consume the failure budget")
	}})
	c.store = &faultStore{Store: c.store, saveErr: errors.New("marker failed")}
	if err := c.Join(t.Context(), task.ID()); err != nil {
		t.Fatal(err)
	}
	if c.Pending(task.ID()) || mustCoordinator(t, dir, Options{}).Pending(task.ID()) {
		t.Fatal("successful removal left a pending intent")
	}
}

func TestFailedCleanupMarkerRetriesWithoutDestroy(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	c := mustCoordinator(t, dir, Options{})
	task := mustPrepare(t, c, "sandbox")
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	c = mustCoordinator(t, dir, Options{Execute: func(context.Context, *Task) error {
		calls.Add(1)
		return nil
	}})
	base := c.store
	markerErr, removeErr := errors.New("marker failed"), errors.New("remove failed")
	c.store = &faultStore{Store: base, saveErr: markerErr, removeErr: removeErr}
	err := c.Join(t.Context(), task.ID())
	if !errors.Is(err, markerErr) || !errors.Is(err, removeErr) || !c.Pending(task.ID()) {
		t.Fatalf("expected both errors and a pending task, got %v", err)
	}
	c.store = &faultStore{Store: base, removeErr: errors.New("remove failed")}
	if err := c.Join(t.Context(), task.ID()); err == nil || calls.Load() != 1 {
		t.Fatalf("marker retry: calls=%d err=%v", calls.Load(), err)
	}
	recovered := mustCoordinator(t, dir, Options{}).Task(task.ID())
	if recovered == nil || !recovered.Snapshot().Cleaned {
		t.Fatal("marker was not persisted on retry")
	}
}

func TestRememberRequiresAllocation(t *testing.T) {
	c := mustCoordinator(t, t.TempDir(), Options{})
	task := mustPrepare(t, c, "sandbox")
	if _, err := task.Remember(Evidence{Identities: []Identity{{PID: 42, StartTime: 123}}}); err == nil {
		t.Fatal("Remember accepted evidence before allocation started")
	}
	if len(task.Snapshot().Evidence.Identities) != 0 {
		t.Fatal("Remember mutated in-memory evidence before allocation")
	}
	if err := task.BeginAllocation(); err != nil {
		t.Fatal(err)
	}
	if _, err := task.Remember(Evidence{Identities: []Identity{{PID: 42, StartTime: 123}}}); err != nil {
		t.Fatal(err)
	}
}
