package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

type pauseTestAPI struct {
	mu              sync.Mutex
	isolation       bool
	healthy         bool
	ip              string
	inventError     bool
	busy            bool
	conflict        bool
	loseReply       bool
	failPause       string
	lateSandbox     upgradeSandbox
	sandboxes       map[string]int
	snapshots       map[string]upgradeSandbox
	resumed         []string
	resumeErrors    map[string]masterStatus
	isolationWrites []bool
}

func (api *pauseTestAPI) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()
	write := func(value any) { _ = json.NewEncoder(writer).Encode(value) }
	ret := func(code int, msg string) { write(map[string]any{"ret": masterStatus{Code: code, Message: msg}}) }
	switch req.URL.Path {
	case "/internal/v1/nodes/node-one":
		write(upgradeNode{IP: api.ip, Healthy: api.healthy, SchedulingDisabled: api.isolation})
	case "/internal/v1/nodes/node-one/isolation":
		api.isolation = req.Method == http.MethodPut
		api.isolationWrites = append(api.isolationWrites, api.isolation)
		writer.WriteHeader(http.StatusOK)
	case "/cube/sandbox/inventory":
		if req.URL.Query().Get("host_id") != "node-one" || api.inventError {
			ret(130404, "inventory unavailable")
			return
		}
		data := []upgradeSandbox{}
		for id, status := range api.sandboxes {
			snapshot := api.snapshots[id]
			snapshot.ID, snapshot.Status = id, status
			data = append(data, snapshot)
		}
		if late := api.lateSandbox; late.ID != "" {
			api.sandboxes[late.ID] = late.Status
			if api.snapshots == nil {
				api.snapshots = map[string]upgradeSandbox{}
			}
			api.snapshots[late.ID] = late
			api.lateSandbox = upgradeSandbox{}
		}
		write(map[string]any{"ret": masterStatus{Code: masterSuccess}, "data": data})
	case "/cube/sandbox/update":
		var body map[string]any
		if json.NewDecoder(req.Body).Decode(&body) != nil || body["requestID"] == "" || body["timeout"] != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		id, _ := body["sandbox_id"].(string)
		if body["action"] == "pause" {
			if !api.isolation || api.sandboxes[id] != sandboxRunning {
				ret(400, "not running or not isolated")
				return
			}
			if api.busy {
				ret(409, "terminate exec tasks first")
				return
			}
			if api.conflict {
				ret(masterConflict, "sandbox lifecycle operation in progress; retry later")
				return
			}
			if id == api.failPause {
				writer.WriteHeader(http.StatusBadGateway)
				return
			}
			api.sandboxes[id] = sandboxPaused
			if api.loseReply {
				writer.WriteHeader(http.StatusGatewayTimeout)
				return
			}
		} else if body["action"] == "resume" {
			api.resumed = append(api.resumed, id)
			if status, ok := api.resumeErrors[id]; ok {
				write(map[string]any{"ret": status})
				return
			}
			if state, found := api.sandboxes[id]; !found {
				ret(400, "sandbox not found")
				return
			} else if state == sandboxRunning {
				ret(400, "sandbox "+id+" is already running")
				return
			} else if state == sandboxPausing {
				ret(masterConflict, "sandbox lifecycle operation in progress; retry later")
				return
			}
			api.sandboxes[id] = sandboxRunning
		}
		ret(masterSuccess, "")
	default:
		writer.WriteHeader(http.StatusNotFound)
	}
}

func pauseFixture(t *testing.T, api *pauseTestAPI) (func() *pauseResumeStrategy, *core.Node, *apps.StatefulSet, func(time.Duration)) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	set := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cube-node-one", Namespace: "test", UID: "statefulset", Annotations: map[string]string{targetNode: "node-one", upgradePhaseKey: preparingPhase}}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Namespace: set.Namespace, OwnerReferences: []metav1.OwnerReference{{UID: set.UID, Controller: ptr.To(true)}}},
		Status: core.PodStatus{PodIP: "pod-address", StartTime: ptr.To(metav1.NewTime(time.Now().Add(time.Hour))), Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-one"}, Status: core.NodeStatus{Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}}}
	ctrl := &controller{client: fake.NewSimpleClientset(pod), namespace: set.Namespace}
	clock := time.Now()
	return func() *pauseResumeStrategy {
		strategy, err := newPauseResumeStrategy(ctrl, settings{OpsEndpoint: server.URL, MasterEndpoint: server.URL, UpgradeStrategy: upgradeStrategyConfig{Type: pauseResume, PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 600, PauseConcurrency: 8, ResumeConcurrency: 8}}})
		if err != nil {
			t.Fatal(err)
		}
		strategy.now = func() time.Time { return clock }
		return strategy
	}, node, set, func(delay time.Duration) { clock = clock.Add(delay) }
}

func TestPauseResumeLifecycle(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual-isolation-%v", manual), func(t *testing.T) {
			api := &pauseTestAPI{isolation: manual, healthy: true, ip: "pod-address", loseReply: true,
				sandboxes: map[string]int{"running": sandboxRunning, "wake-early": sandboxRunning, "removed": sandboxRunning, "user-paused": sandboxPaused}}
			newStrategy, node, set, advance := pauseFixture(t, api)
			ctx := context.Background()
			strategy := newStrategy()
			prepare := func(expected string, ready bool) {
				t.Helper()
				got, phase, err := strategy.Prepare(ctx, node, set, nil)
				if err != nil || got != ready || phase != expected {
					t.Fatalf("prepare = %v, %s, %v; want %v, %s", got, phase, err, ready, expected)
				}
			}
			prepare("isolating", false)
			prepare("isolating", false)
			advance(schedulerSync)
			prepare("pausing", false)
			strategy = newStrategy()
			prepare("resuming", true)
			api.mu.Lock()
			api.ip = "old-address"
			api.sandboxes["wake-early"] = sandboxRunning
			delete(api.sandboxes, "removed")
			api.mu.Unlock()
			if done, phase, err := strategy.Finalize(ctx, node, set); done || phase != "waiting-node-ready" || err != nil {
				t.Fatalf("must wait for the replacement Pod IP: %v, %s, %v", done, phase, err)
			}
			api.mu.Lock()
			api.ip = "pod-address"
			api.mu.Unlock()
			if !manual {
				if done, phase, err := strategy.Finalize(ctx, node, set); done || phase != "unisolating" || err != nil {
					t.Fatalf("must wait for the isolation change: %v, %s, %v", done, phase, err)
				}
				advance(schedulerSync)
			}
			if done, phase, err := strategy.Finalize(ctx, node, set); !done || phase != "" || err != nil {
				t.Fatalf("finalize = %v, %s, %v", done, phase, err)
			}
			if _, err := strategy.loadState(ctx, set); !apierrors.IsNotFound(err) {
				t.Fatalf("upgrade state should be deleted: %v", err)
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			slices.Sort(api.resumed)
			if api.sandboxes["running"] != sandboxRunning || api.sandboxes["user-paused"] != sandboxPaused || !slices.Equal(api.resumed, []string{"removed", "running", "wake-early"}) {
				t.Fatalf("unexpected states: %v; resume calls: %v", api.sandboxes, api.resumed)
			}
			if api.isolation != manual || (manual && len(api.isolationWrites) != 0) || (!manual && !slices.Equal(api.isolationWrites, []bool{true, false})) {
				t.Fatalf("unexpected isolation changes: %v", api.isolationWrites)
			}
		})
	}
}

func TestPauseResumeDropsOnlyUnavailableSnapshots(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("abort=%v", abort), func(t *testing.T) {
			ctx := context.Background()
			api := &pauseTestAPI{healthy: true, ip: "pod-address", sandboxes: map[string]int{"retry": sandboxPaused}, resumeErrors: map[string]masterStatus{
				"missing":  {Code: masterParams, Message: "no pause snapshot for sandbox missing", Reason: "resume_unrecoverable"},
				"failed":   {Code: masterParams, Message: "cannot resume: pause snapshot status=FAILED (snapshot creation failed)", Reason: "resume_unrecoverable"},
				"running":  {Code: 130490, Message: "sandbox running is already running"},
				"retry":    {Code: masterParams, Message: "cannot resume: pause snapshot status=CREATING"},
				"heal":     {Code: masterParams, Message: "cannot resume: pause timeout heal complete failed: connection lost"},
				"gone":     {Code: masterParams, Message: "cannot resume: pause rpc timed out and sandbox has exited or is missing", Reason: "resume_unrecoverable"},
				"db":       {Code: masterParams, Message: "volume unavailable"},
				"probe":    {Code: masterParams, Message: "cannot resume: pause rpc timed out and cubelet is not PAUSED"},
				"unmarked": {Code: masterParams, Message: "cannot resume: pause snapshot status=FAILED"},
				"conflict": {Code: masterConflict, Message: "sandbox lifecycle operation in progress; retry later"},
			}}
			newStrategy, node, set, _ := pauseFixture(t, api)
			strategy := newStrategy()
			if _, _, err := strategy.Prepare(ctx, node, set, nil); err != nil {
				t.Fatal(err)
			}
			state, err := strategy.loadState(ctx, set)
			if err != nil {
				t.Fatal(err)
			}
			state.recordPaused("missing", "failed", "running", "retry", "heal", "gone", "db", "probe", "unmarked", "conflict")
			state.IsolatedByUpgrade = false
			if err := strategy.saveState(ctx, state, false); err != nil {
				t.Fatal(err)
			}
			finish := func() (bool, error) {
				if abort {
					return strategy.Abort(ctx, set, false)
				}
				done, _, err := strategy.Finalize(ctx, node, set)
				return done, err
			}
			if done, err := finish(); done || err != nil {
				t.Fatalf("retryable resumes did not hold the phase: %v, %v", done, err)
			}
			strategy = newStrategy()
			state, err = strategy.loadState(ctx, set)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(state.paused)
			if !slices.Equal(state.paused, []string{"conflict", "db", "heal", "probe", "retry", "unmarked"}) {
				t.Fatalf("unexpected remaining recovery list: %v", state.paused)
			}
			api.mu.Lock()
			api.resumeErrors = nil
			api.mu.Unlock()
			if abort {
				set.Annotations[upgradeStrategyKey] = pauseResume
				ctrl := &controller{client: fake.NewSimpleClientset(set), namespace: set.Namespace}
				options := settings{strategy: strategy}
				if err := ctrl.abortUpgrade(ctx, options, set, false); err != nil {
					t.Fatal(err)
				}
				updated, err := ctrl.client.AppsV1().StatefulSets(set.Namespace).Get(ctx, set.Name, metav1.GetOptions{})
				if err != nil || updated.Annotations[upgradePhaseKey] != "" {
					t.Fatalf("abort did not release the rollout slot: %v, %v", updated, err)
				}
			} else if done, err := finish(); !done || err != nil {
				t.Fatalf("recovery did not finish when retries converged: %v, %v", done, err)
			}
			if _, err := strategy.loadState(ctx, set); !apierrors.IsNotFound(err) {
				t.Fatalf("upgrade state still exists: %v", err)
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			if api.sandboxes["retry"] != sandboxRunning {
				t.Fatal("retryable sandbox was not resumed")
			}
		})
	}
}

func TestPauseResumeBusyAndAbort(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", sandboxes: map[string]int{"first": sandboxRunning}}
	newStrategy, node, set, advance := pauseFixture(t, api)
	strategy := newStrategy()
	ctx := context.Background()
	prepare := func() (bool, error) {
		ready, _, err := strategy.Prepare(ctx, node, set, nil)
		return ready, err
	}
	for range 2 {
		if ready, err := prepare(); ready || err != nil {
			t.Fatalf("must isolate before pausing: %v, %v", ready, err)
		}
	}
	advance(schedulerSync)
	if ready, err := prepare(); ready || err != nil {
		t.Fatalf("must pause before replacement: %v, %v", ready, err)
	}
	api.mu.Lock()
	api.sandboxes["busy"] = sandboxRunning
	api.inventError = true
	api.busy = true
	api.mu.Unlock()
	if ready, err := prepare(); ready || err == nil {
		t.Fatalf("inventory failure must block replacement: %v, %v", ready, err)
	}
	api.mu.Lock()
	api.inventError = false
	api.mu.Unlock()
	for range 2 {
		if ready, err := prepare(); ready || err != nil {
			t.Fatalf("busy sandbox must be retried: %v, %v", ready, err)
		}
	}
	api.mu.Lock()
	api.busy, api.conflict = false, true
	api.sandboxes["locked"] = sandboxRunning
	api.mu.Unlock()
	if ready, err := prepare(); ready || err != nil {
		t.Fatalf("a lifecycle lock conflict must retry: %v, %v", ready, err)
	}
	state, err := strategy.loadState(ctx, set)
	if err != nil || !slices.Equal(state.paused, []string{"busy", "first"}) {
		t.Fatalf("a newly rejected pause must not stay in the recovery list: %v, %v", state, err)
	}
	advance(time.Duration(strategy.config.DrainTimeoutSeconds) * time.Second)
	if ready, err := prepare(); ready || err == nil || !strings.Contains(err.Error(), "Pod replacement is blocked") {
		t.Fatalf("drain timeout must block replacement: %v, %v", ready, err)
	}
	if done, err := strategy.Abort(ctx, set, false); done || err != nil {
		t.Fatalf("abort must wait for unisolation: %v %v", done, err)
	}
	advance(schedulerSync)
	if done, err := strategy.Abort(ctx, set, false); !done || err != nil {
		t.Fatalf("abort must finish: %v %v", done, err)
	}
	if _, err := strategy.loadState(ctx, set); !apierrors.IsNotFound(err) {
		t.Fatalf("abort must remove upgrade state: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	slices.Sort(api.resumed)
	if api.isolation || api.sandboxes["first"] != sandboxRunning || !slices.Equal(api.resumed, []string{"busy", "first"}) {
		t.Fatalf("abort must restore or check only tracked sandboxes: %v, %v", api.sandboxes, api.resumed)
	}
}

func TestPauseResumeBatchesFromPersistedState(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", sandboxes: make(map[string]int)}
	newStrategy, node, set, _ := pauseFixture(t, api)
	strategy := newStrategy()
	ctx := context.Background()
	if _, _, err := strategy.Prepare(ctx, node, set, nil); err != nil {
		t.Fatal(err)
	}
	state, err := strategy.loadState(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	state.IsolatedByUpgrade = false
	for index := range 2100 {
		id := fmt.Sprintf("sandbox-%04d", index)
		state.paused = append(state.paused, id)
		api.sandboxes[id] = sandboxPaused
	}
	if err := strategy.saveState(ctx, state, false); err != nil {
		t.Fatal(err)
	}
	strategy = newStrategy()
	loaded, err := strategy.loadState(ctx, set)
	if err != nil || !slices.Equal(loaded.paused, state.paused) {
		t.Fatalf("persisted IDs did not round trip: %v", err)
	}
	for step := range (2100 + upgradeBatchSize - 1) / upgradeBatchSize {
		done, phase, err := strategy.Finalize(ctx, node, set)
		expected := min(2100, (step+1)*upgradeBatchSize)
		api.mu.Lock()
		count := len(api.resumed)
		api.mu.Unlock()
		if err != nil || done != (expected == 2100) || count != expected {
			t.Fatalf("batch %d: done=%v phase=%s err=%v resumed=%d, want %d", step, done, phase, err, count, expected)
		}
	}
}

func TestPauseFailureDoesNotBlockNextBatch(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", failPause: "blocked", sandboxes: map[string]int{"blocked": sandboxRunning}}
	newStrategy, node, set, advance := pauseFixture(t, api)
	ctx := context.Background()
	prepare := func(s *pauseResumeStrategy) {
		t.Helper()
		if ready, _, err := s.Prepare(ctx, node, set, nil); ready || err != nil {
			t.Fatalf("node should still be draining: %v, %v", ready, err)
		}
	}
	strategy := newStrategy()
	prepare(strategy)
	advance(schedulerSync)
	prepare(strategy)
	api.mu.Lock()
	for index := range upgradeBatchSize {
		api.sandboxes[fmt.Sprintf("next-%d", index)] = sandboxRunning
	}
	api.mu.Unlock()
	strategy = newStrategy()
	prepare(strategy)
	state, err := strategy.loadState(ctx, set)
	if err != nil || len(state.paused) != upgradeBatchSize+1 {
		t.Fatalf("first failure must not block the next batch: %v, %v", state, err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	for id, status := range api.sandboxes {
		if id != "blocked" && status != sandboxPaused {
			t.Fatalf("sandbox %s was not paused", id)
		}
	}
}

func TestFailedPauseUnknownBlocksReplacement(t *testing.T) {
	for _, retry := range []bool{false, true} {
		api := &pauseTestAPI{failPause: "blocked", sandboxes: map[string]int{"blocked": sandboxRunning}}
		factory, node, set, advance := pauseFixture(t, api)
		strategy := factory()
		ctx := context.Background()
		requireProgress := func() {
			t.Helper()
			if ready, _, err := strategy.Prepare(ctx, node, set, nil); ready || err != nil {
				t.Fatalf("expected drain to continue: ready=%t err=%v", ready, err)
			}
		}
		requireProgress()
		advance(schedulerSync)
		requireProgress()
		api.mu.Lock()
		api.sandboxes["blocked"] = sandboxUnknown
		api.sandboxes["other"] = sandboxRunning
		api.mu.Unlock()
		requireProgress()
		requireProgress()
		api.mu.Lock()
		other := api.sandboxes["other"]
		if retry {
			api.sandboxes["blocked"] = sandboxRunning
			api.failPause = ""
		}
		api.mu.Unlock()
		if other != sandboxPaused {
			t.Fatal("the unknown sandbox must not block other pauses")
		}
		if retry {
			requireProgress()
			if ready, _, err := strategy.Prepare(ctx, node, set, nil); !ready || err != nil {
				t.Fatalf("expected drain after a successful retry: ready=%t err=%v", ready, err)
			}
		} else {
			advance(time.Duration(strategy.config.DrainTimeoutSeconds) * time.Second)
			if ready, _, err := strategy.Prepare(ctx, node, set, nil); ready || err == nil {
				t.Fatalf("unknown sandbox must block replacement at timeout: ready=%t err=%v", ready, err)
			}
		}
	}
}

func TestAbortWaitsForInFlightPause(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", sandboxes: map[string]int{"tracked": sandboxRunning}}
	newStrategy, node, set, advance := pauseFixture(t, api)
	ctx := context.Background()
	strategy := newStrategy()
	if _, _, err := strategy.Prepare(ctx, node, set, nil); err != nil {
		t.Fatal(err)
	}
	state, err := strategy.loadState(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	state.recordPaused("tracked")
	if err := strategy.saveState(ctx, state, false); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.sandboxes["tracked"] = sandboxPausing
	api.mu.Unlock()
	strategy = newStrategy()
	if done, err := strategy.Abort(ctx, set, false); done || err != nil {
		t.Fatalf("abort has not restored anything yet: %v, %v", done, err)
	}
	advance(schedulerSync)
	if done, err := strategy.Abort(ctx, set, false); done || err != nil {
		t.Fatalf("the lifecycle lock must leave recovery in progress: %v, %v", done, err)
	}
	state, err = strategy.loadState(ctx, set)
	if err != nil || !slices.Equal(state.paused, []string{"tracked"}) {
		t.Fatalf("in-flight sandbox must stay tracked: %v, %v", state, err)
	}
	api.mu.Lock()
	api.sandboxes["tracked"] = sandboxPaused
	api.mu.Unlock()
	if done, err := strategy.Abort(ctx, set, false); !done || err != nil {
		t.Fatalf("abort must recover a late successful pause: %v, %v", done, err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.sandboxes["tracked"] != sandboxRunning || api.isolation {
		t.Fatalf("late pause was not recovered: %v", api.sandboxes)
	}
}

func TestExplicitRetirementDoesNotWaitForPod(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", sandboxes: map[string]int{"tracked": sandboxRunning}}
	newStrategy, node, set, advance := pauseFixture(t, api)
	ctx := context.Background()
	strategy := newStrategy()
	if _, _, err := strategy.Prepare(ctx, node, set, nil); err != nil {
		t.Fatal(err)
	}
	advance(schedulerSync)
	if _, _, err := strategy.Prepare(ctx, node, set, nil); err != nil {
		t.Fatal(err)
	}
	if err := strategy.pods.Delete(ctx, set.Name+"-0", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if done, err := strategy.Abort(ctx, set, false); done || err != nil {
		t.Fatalf("rollback must still wait for a healthy Pod: %v, %v", done, err)
	}
	if done, err := strategy.Abort(ctx, set, true); !done || err != nil {
		t.Fatalf("explicit retirement must complete without the Pod: %v, %v", done, err)
	}
	if _, err := strategy.loadState(ctx, set); !apierrors.IsNotFound(err) {
		t.Fatalf("retirement must remove the upgrade state: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.isolation || api.sandboxes["tracked"] != sandboxPaused || len(api.resumed) != 0 {
		t.Fatalf("retirement must release its isolation without resuming: %v", api.sandboxes)
	}
}

func TestPauseResumeRechecksEmptyInventory(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", lateSandbox: upgradeSandbox{ID: "late", Status: sandboxRunning}, sandboxes: make(map[string]int)}
	newStrategy, node, set, advance := pauseFixture(t, api)
	ctx := context.Background()
	strategy := newStrategy()
	delete(set.Annotations, upgradePhaseKey)
	if ready, phase, err := strategy.Prepare(ctx, node, set, nil); ready || phase != "" || err != nil {
		t.Fatalf("an unstable Pod must not start preparation: %v, %s, %v", ready, phase, err)
	}
	set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "ready", UpdateRevision: "ready"}
	if ready, phase, err := strategy.Prepare(ctx, node, set, nil); ready || phase != "isolating" || err != nil {
		t.Fatalf("a stable Pod must request preparation: %v, %s, %v", ready, phase, err)
	}
	if _, err := strategy.loadState(ctx, set); !apierrors.IsNotFound(err) {
		t.Fatalf("preparation must be armed before creating state: %v", err)
	}
	set.Annotations[upgradePhaseKey] = preparingPhase
	if _, _, err := strategy.Prepare(ctx, node, set, nil); err != nil {
		t.Fatal(err)
	}
	advance(schedulerSync)
	if ready, phase, err := strategy.Prepare(ctx, node, set, nil); ready || phase != "pausing" || err != nil {
		t.Fatalf("late placement must prevent replacement: %v, %s, %v", ready, phase, err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.sandboxes["late"] != sandboxPaused {
		t.Fatal("late sandbox was not paused")
	}
}

func TestEmptyUpgradeStateIDs(t *testing.T) {
	encoded, err := encodeSandboxIDs(nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := decodeSandboxIDs(encoded); len(ids) != 0 || err != nil {
		t.Fatalf("empty gzip must not yield a sandbox ID: %v, %v", ids, err)
	}
}

func TestRunningBatchReentersTrackedCreatingPaused(t *testing.T) {
	inventory := []upgradeSandbox{
		{ID: "tracked-creating", Status: sandboxPaused, PauseStatus: "CREATING", PauseSnapshotID: "snap-1", RemoteStatus: "pending"},
		{ID: "prepaused-creating", Status: sandboxPaused, PauseStatus: "CREATING", PauseSnapshotID: "snap-2", RemoteStatus: "pending"},
		{ID: "prepaused-no-snap", Status: sandboxPaused, PauseStatus: "CREATING", RemoteStatus: "pending"},
		{ID: "tracked-ready", Status: sandboxPaused, PauseStatus: "READY", PauseSnapshotID: "snap-3", RemoteStatus: "ready"},
		{ID: "prepaused-ready", Status: sandboxPaused, PauseStatus: "READY", PauseSnapshotID: "snap-4", RemoteStatus: "ready"},
	}
	batch, reconcile, inFlight, err := runningBatch(inventory, []string{"tracked-creating", "tracked-ready"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inFlight {
		t.Fatal("expected inFlight=false")
	}
	if !slices.Equal(batch, []string{"tracked-creating"}) {
		t.Fatalf("expected tracked CREATING paused sandbox in batch, got %v", batch)
	}
	if len(reconcile) != 1 || reconcile[0].ID != "prepaused-creating" || reconcile[0].PauseSnapshotID != "snap-2" {
		t.Fatalf("expected only untracked CREATING sandbox with snapshot ID in reconcile, got %+v", reconcile)
	}
}

func TestPauseResumePrepareHealsCreatingPausedSandbox(t *testing.T) {
	var mu sync.Mutex
	isolated := false
	pauseCalls := 0
	sandboxStatus := sandboxRunning
	pauseStatus := ""
	remoteStatus := ""

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		write := func(v any) { _ = json.NewEncoder(writer).Encode(v) }
		switch req.URL.Path {
		case "/internal/v1/nodes/node-one":
			write(upgradeNode{IP: "pod-address", Healthy: true, SchedulingDisabled: isolated})
		case "/internal/v1/nodes/node-one/isolation":
			isolated = req.Method == http.MethodPut
			writer.WriteHeader(http.StatusOK)
		case "/cube/sandbox/inventory":
			write(map[string]any{
				"ret": masterStatus{Code: masterSuccess},
				"data": []upgradeSandbox{{
					ID:           "sb-1",
					Status:       sandboxStatus,
					Backend:      "cubestor",
					PauseStatus:  pauseStatus,
					RemoteStatus: remoteStatus,
				}},
			})
		case "/cube/sandbox/update":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body["action"] == "pause" {
				pauseCalls++
				if pauseCalls == 1 {
					// Simulate Cubelet paused but Master Complete DB write failed -> CREATING + pending.
					sandboxStatus = sandboxPaused
					pauseStatus = "CREATING"
					remoteStatus = "pending"
					write(map[string]any{"ret": masterStatus{Code: 130594, Message: "pause ok on cubelet but master meta failed"}})
					return
				}
				// Re-entered idempotent pause reconciles CREATING -> READY and unlocks upload.
				pauseStatus = "READY"
				remoteStatus = "ready"
				write(map[string]any{"ret": masterStatus{Code: masterSuccess}})
				return
			}
			sandboxStatus = sandboxRunning
			pauseStatus = ""
			remoteStatus = ""
			write(map[string]any{"ret": masterStatus{Code: masterSuccess}})
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := fake.NewSimpleClientset(&core.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cube-node-node-one-0", Namespace: "cube-system", OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "cube-node-node-one", UID: "set-uid", Controller: ptr.To(true)}}},
		Status:     core.PodStatus{PodIP: "pod-address", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
	})
	now := time.Unix(1700000000, 0)
	strategy := &pauseResumeStrategy{
		api:     upgradeAPI{client: server.Client(), ops: server.URL, master: server.URL},
		configs: client.CoreV1().ConfigMaps("cube-system"),
		pods:    client.CoreV1().Pods("cube-system"),
		config:  pauseResumeConfig{DrainTimeoutSeconds: 60, PauseConcurrency: 2, ResumeConcurrency: 2, UploadPolicy: uploadPolicyUpload, UploadTimeoutSeconds: 60},
		now:     func() time.Time { return now },
	}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-one"}}
	set := &apps.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cube-node-node-one", Namespace: "cube-system", UID: "set-uid", Annotations: map[string]string{targetNode: "node-one", upgradePhaseKey: preparingPhase}},
		Status:     apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "r1", UpdateRevision: "r1"},
	}

	ctx := context.Background()
	// 1. Isolate node
	if ready, _, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); ready || err != nil {
		t.Fatalf("isolate step: ready=%v err=%v", ready, err)
	}
	now = now.Add(schedulerSync)
	// 2. First pause leaves PAUSED + CREATING + pending
	if ready, phase, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); ready || phase != "pausing" || err != nil {
		t.Fatalf("first pause step: ready=%v phase=%s err=%v", ready, phase, err)
	}
	// 3. Next Prepare re-enters pause for tracked PAUSED+CREATING and reconciles it to READY+ready
	if ready, phase, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); ready || phase != "pausing" || err != nil {
		t.Fatalf("reconcile pause step: ready=%v phase=%s err=%v", ready, phase, err)
	}
	// 4. Subsequent Prepare sees READY+ready and completes drain
	if ready, phase, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); !ready || phase != "resuming" || err != nil {
		t.Fatalf("drain completion step: ready=%v phase=%s err=%v", ready, phase, err)
	}
	mu.Lock()
	gotCalls := pauseCalls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("expected 2 pause calls (initial + reconcile), got %d", gotCalls)
	}
}

func TestPauseResumePrepareReconcilesUntrackedCreatingSandboxWithoutResuming(t *testing.T) {
	var mu sync.Mutex
	isolated := false
	pausedActions := map[string]int{}
	expectedSnaps := map[string]string{}
	resumedActions := map[string]int{}
	runStatus := sandboxRunning
	runPauseStatus := ""
	runRemoteStatus := ""
	prePauseStatus := "CREATING"
	preRemoteStatus := "pending"

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		write := func(v any) { _ = json.NewEncoder(writer).Encode(v) }
		switch req.URL.Path {
		case "/internal/v1/nodes/node-one":
			write(upgradeNode{IP: "pod-address", Healthy: true, SchedulingDisabled: isolated})
		case "/internal/v1/nodes/node-one/isolation":
			isolated = req.Method == http.MethodPut
			writer.WriteHeader(http.StatusOK)
		case "/cube/sandbox/inventory":
			write(map[string]any{
				"ret": masterStatus{Code: masterSuccess},
				"data": []upgradeSandbox{
					{ID: "run-1", Status: runStatus, Backend: "cubestor", PauseStatus: runPauseStatus, RemoteStatus: runRemoteStatus},
					{ID: "pre-1", Status: sandboxPaused, Backend: "cubestor", PauseSnapshotID: "snap-pre-1", PauseStatus: prePauseStatus, RemoteStatus: preRemoteStatus},
				},
			})
		case "/cube/sandbox/update":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			id, _ := body["sandbox_id"].(string)
			action, _ := body["action"].(string)
			if action == "pause" {
				pausedActions[id]++
				if exp, ok := body["expected_pause_snapshot_id"].(string); ok {
					expectedSnaps[id] = exp
				}
				if id == "run-1" {
					runStatus = sandboxPaused
					runPauseStatus = "READY"
					runRemoteStatus = "ready"
				} else if id == "pre-1" {
					prePauseStatus = "READY"
					preRemoteStatus = "ready"
				}
			} else if action == "resume" {
				resumedActions[id]++
				if id == "run-1" {
					runStatus = sandboxRunning
					runPauseStatus = ""
					runRemoteStatus = ""
				}
			}
			write(map[string]any{"ret": masterStatus{Code: masterSuccess}})
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := fake.NewSimpleClientset(&core.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cube-node-node-one-0", Namespace: "cube-system", OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "cube-node-node-one", UID: "set-uid", Controller: ptr.To(true)}}},
		Status:     core.PodStatus{PodIP: "pod-address", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
	})
	now := time.Unix(1700000000, 0)
	strategy := &pauseResumeStrategy{
		api:     upgradeAPI{client: server.Client(), ops: server.URL, master: server.URL},
		configs: client.CoreV1().ConfigMaps("cube-system"),
		pods:    client.CoreV1().Pods("cube-system"),
		config:  pauseResumeConfig{DrainTimeoutSeconds: 60, PauseConcurrency: 2, ResumeConcurrency: 2, UploadPolicy: uploadPolicyUpload, UploadTimeoutSeconds: 60},
		now:     func() time.Time { return now },
	}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-one"}}
	set := &apps.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cube-node-node-one", Namespace: "cube-system", UID: "set-uid", Annotations: map[string]string{targetNode: "node-one", upgradePhaseKey: preparingPhase}},
		Status:     apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "r1", UpdateRevision: "r1"},
	}

	ctx := context.Background()
	if ready, _, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); ready || err != nil {
		t.Fatalf("isolate step: ready=%v err=%v", ready, err)
	}
	now = now.Add(schedulerSync)
	// Step 2: pause running sandbox run-1 (tracked)
	if ready, phase, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); ready || phase != "pausing" || err != nil {
		t.Fatalf("pause running step: ready=%v phase=%s err=%v", ready, phase, err)
	}
	// Step 3: reconcile untracked pre-paused CREATING sandbox pre-1 (must NOT be tracked)
	if ready, phase, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); ready || phase != "pausing" || err != nil {
		t.Fatalf("reconcile untracked step: ready=%v phase=%s err=%v", ready, phase, err)
	}
	// Step 4: drain completes now that both sandboxes are READY+ready
	if ready, phase, err := strategy.Prepare(ctx, node, set, []string{"cubestor"}); !ready || phase != "resuming" || err != nil {
		t.Fatalf("drain completion step: ready=%v phase=%s err=%v", ready, phase, err)
	}
	state, err := strategy.loadState(ctx, set)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if !slices.Equal(state.paused, []string{"run-1"}) {
		t.Fatalf("expected only run-1 tracked in state.paused, got %v", state.paused)
	}
	// Step 5: Finalize unisolates first, then resumes only run-1, never pre-1
	if done, phase, err := strategy.Finalize(ctx, node, set); done || phase != "unisolating" || err != nil {
		t.Fatalf("finalize unisolate step: done=%v phase=%s err=%v", done, phase, err)
	}
	now = now.Add(schedulerSync)
	if done, _, err := strategy.Finalize(ctx, node, set); !done || err != nil {
		t.Fatalf("finalize resume step: done=%v err=%v", done, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if pausedActions["pre-1"] != 1 || pausedActions["run-1"] != 1 {
		t.Fatalf("unexpected pause calls: %v", pausedActions)
	}
	if expectedSnaps["pre-1"] != "snap-pre-1" {
		t.Fatalf("expected reconcile pause for pre-1 to carry snap-pre-1, got %q", expectedSnaps["pre-1"])
	}
	if expectedSnaps["run-1"] != "" {
		t.Fatalf("expected normal pause for run-1 without expected_pause_snapshot_id, got %q", expectedSnaps["run-1"])
	}
	if resumedActions["run-1"] != 1 || resumedActions["pre-1"] != 0 {
		t.Fatalf("pre-paused sandbox must never be resumed: %v", resumedActions)
	}
}

func TestPauseResumePrepareSkipsUntrackedCreatingWhenGateFalse(t *testing.T) {
	var mu sync.Mutex
	isolated := false
	pauseCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		write := func(v any) { _ = json.NewEncoder(writer).Encode(v) }
		switch req.URL.Path {
		case "/internal/v1/nodes/node-one":
			write(upgradeNode{IP: "pod-address", Healthy: true, SchedulingDisabled: isolated})
		case "/internal/v1/nodes/node-one/isolation":
			isolated = req.Method == http.MethodPut
			writer.WriteHeader(http.StatusOK)
		case "/cube/sandbox/inventory":
			write(map[string]any{
				"ret": masterStatus{Code: masterSuccess},
				"data": []upgradeSandbox{
					{ID: "pre-1", Status: sandboxPaused, Backend: "xfs", PauseSnapshotID: "snap-pre-1", PauseStatus: "CREATING"},
				},
			})
		case "/cube/sandbox/update":
			pauseCalls++
			write(map[string]any{"ret": masterStatus{Code: masterSuccess}})
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := fake.NewSimpleClientset(&core.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cube-node-node-one-0", Namespace: "cube-system", OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "cube-node-node-one", UID: "set-uid", Controller: ptr.To(true)}}},
		Status:     core.PodStatus{PodIP: "pod-address", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
	})
	now := time.Unix(1700000000, 0)
	strategy := &pauseResumeStrategy{
		api:     upgradeAPI{client: server.Client(), ops: server.URL, master: server.URL},
		configs: client.CoreV1().ConfigMaps("cube-system"),
		pods:    client.CoreV1().Pods("cube-system"),
		config:  pauseResumeConfig{DrainTimeoutSeconds: 60, PauseConcurrency: 2, ResumeConcurrency: 2, UploadPolicy: uploadPolicyLocal},
		now:     func() time.Time { return now },
	}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-one"}}
	set := &apps.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cube-node-node-one", Namespace: "cube-system", UID: "set-uid", Annotations: map[string]string{targetNode: "node-one", upgradePhaseKey: preparingPhase}},
		Status:     apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "r1", UpdateRevision: "r1"},
	}

	ctx := context.Background()
	if ready, _, err := strategy.Prepare(ctx, node, set, nil); ready || err != nil {
		t.Fatalf("isolate step: ready=%v err=%v", ready, err)
	}
	now = now.Add(schedulerSync)
	if ready, phase, err := strategy.Prepare(ctx, node, set, nil); !ready || phase != "resuming" || err != nil {
		t.Fatalf("expected drain to succeed without reconciling untracked CREATING when gate=false, got ready=%v phase=%s err=%v", ready, phase, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if pauseCalls != 0 {
		t.Fatalf("expected 0 pause calls when gate=false, got %d", pauseCalls)
	}
}
