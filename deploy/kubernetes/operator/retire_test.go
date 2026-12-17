package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

type retireAPIServer struct {
	mu               sync.Mutex
	isolated         bool
	check            nodeDeleteCheck
	checkStatus      int
	checkPlainStatus int
	deleteStatus     int
	checkCalls       int
	isolateCalls     int
	isolateDetail    string
	deleteCalls      int
}

func (s *retireAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/delete-check"):
		s.checkCalls++
		if s.checkPlainStatus != 0 {
			w.WriteHeader(s.checkPlainStatus)
			return
		}
		if s.checkStatus != 0 {
			if s.checkStatus == http.StatusNotFound {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"node not found"}`))
				return
			}
			w.WriteHeader(s.checkStatus)
			return
		}
		out := s.check
		out.Isolated = s.isolated
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/isolation"):
		s.isolateCalls++
		var body struct {
			Detail string `json:"detail"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.isolateDetail = body.Detail
		s.isolated = true
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/internal/v1/nodes/"):
		s.deleteCalls++
		status := s.deleteStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
	default:
		http.NotFound(w, r)
	}
}

func (s *retireAPIServer) setCanDelete(canDelete bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.check.CanDelete = canDelete
}

func (s *retireAPIServer) setDeleteStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteStatus = status
}

func (s *retireAPIServer) snapshot() (check, isolate, delete int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkCalls, s.isolateCalls, s.deleteCalls
}

func retireTestNode(name string, ready bool) *core.Node {
	status := core.ConditionFalse
	if ready {
		status = core.ConditionTrue
	}
	return &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: core.NodeStatus{Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: status}}}}
}

func retireTestSet(setName, nodeName string) *apps.StatefulSet {
	return &apps.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: setName, Namespace: "test",
			Labels:      map[string]string{componentLabel: cubeNodeComponent},
			Annotations: map[string]string{targetNode: nodeName},
		},
		Spec: apps.StatefulSetSpec{Replicas: ptr.To[int32](1)},
	}
}

func getRetireSet(t *testing.T, c *controller, name string) *apps.StatefulSet {
	t.Helper()
	set, err := c.client.AppsV1().StatefulSets("test").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get StatefulSet %s: %v", name, err)
	}
	return set
}

func TestRetireWaitsForDeleteCheckThenAutoDeletesNode(t *testing.T) {
	ctx := context.Background()
	api := &retireAPIServer{check: nodeDeleteCheck{
		CanDelete: false, LiveSandboxes: 1, SandboxSpecs: 2, PauseSnapshots: 3,
		SnapshotRuntimeRefs: 4, UploadingSnapshots: 5, JFSStagingBlocks: 6,
	}}
	server := httptest.NewServer(api)
	defer server.Close()

	set := retireTestSet("cube-node-node-a", "node-a")
	client := fake.NewSimpleClientset(set)
	ctrl := &controller{client: client, namespace: "test"}
	node := retireTestNode("node-a", true)
	options := settings{OpsEndpoint: server.URL}

	// First pass: node is not isolated yet, so the operator isolates it and
	// defers scaling until sandboxes/uploads drain.
	if err := ctrl.retire(ctx, set, node, "none", options); err != nil {
		t.Fatalf("retire with blockers: %v", err)
	}
	if got := *getRetireSet(t, ctrl, set.Name).Spec.Replicas; got != 1 {
		t.Fatalf("replicas = %d, want 1 while blocked", got)
	}
	checkCalls, isolateCalls, deleteCalls := api.snapshot()
	if isolateCalls != 1 || checkCalls != 1 || deleteCalls != 0 {
		t.Fatalf("calls check=%d isolate=%d delete=%d, want 1/1/0", checkCalls, isolateCalls, deleteCalls)
	}
	api.mu.Lock()
	detail := api.isolateDetail
	api.mu.Unlock()
	if detail != isolateDetailRetire {
		t.Fatalf("isolate detail = %q, want %q", detail, isolateDetailRetire)
	}

	// Second pass: isolation has synced, so once drain completes the
	// StatefulSet scales down.
	api.setCanDelete(true)
	if err := ctrl.retire(ctx, getRetireSet(t, ctrl, set.Name), node, "none", options); err != nil {
		t.Fatalf("retire after unblock: %v", err)
	}
	if got := *getRetireSet(t, ctrl, set.Name).Spec.Replicas; got != 0 {
		t.Fatalf("replicas = %d, want 0 after unblock", got)
	}
	_, _, deleteCalls = api.snapshot()
	if deleteCalls != 0 {
		t.Fatalf("deleteNode must wait for the Pod to disappear, got %d calls", deleteCalls)
	}

	// Third pass: Pod is gone; CubeOps node removal runs before StatefulSet deletion.
	if err := ctrl.retire(ctx, getRetireSet(t, ctrl, set.Name), node, "none", options); err != nil {
		t.Fatalf("retire finish: %v", err)
	}
	checkCalls, isolateCalls, deleteCalls = api.snapshot()
	if checkCalls != 2 || isolateCalls != 1 || deleteCalls != 1 {
		t.Fatalf("final calls check=%d isolate=%d delete=%d, want 2/1/1", checkCalls, isolateCalls, deleteCalls)
	}
	if _, err := client.AppsV1().StatefulSets("test").Get(ctx, set.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("StatefulSet should be deleted, got %v", err)
	}
}

func TestRetireSkipsGate(t *testing.T) {
	for _, tc := range []struct {
		name string
		node *core.Node
		api  *retireAPIServer
	}{
		{name: "force-retire annotation", node: func() *core.Node {
			n := retireTestNode("node-a", true)
			n.Annotations = map[string]string{forceRetire: "true"}
			return n
		}(), api: &retireAPIServer{}},
		{name: "unready node", node: retireTestNode("node-a", false), api: &retireAPIServer{}},
		{name: "node missing in CubeOps", node: retireTestNode("node-a", true), api: &retireAPIServer{checkStatus: http.StatusNotFound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			server := httptest.NewServer(tc.api)
			defer server.Close()
			set := retireTestSet("cube-node-node-a", "node-a")
			client := fake.NewSimpleClientset(set)
			ctrl := &controller{client: client, namespace: "test"}
			if err := ctrl.retire(ctx, set, tc.node, "none", settings{OpsEndpoint: server.URL}); err != nil {
				t.Fatalf("retire: %v", err)
			}
			if got := *getRetireSet(t, ctrl, set.Name).Spec.Replicas; got != 0 {
				t.Fatalf("replicas = %d, want 0", got)
			}
			checkCalls, isolateCalls, deleteCalls := tc.api.snapshot()
			if isolateCalls != 0 || deleteCalls != 0 {
				t.Fatalf("unexpected API calls check=%d isolate=%d delete=%d", checkCalls, isolateCalls, deleteCalls)
			}
			if tc.name != "node missing in CubeOps" && checkCalls != 0 {
				t.Fatalf("gate should be skipped, checkCalls=%d", checkCalls)
			}
		})
	}
}

func TestRetireRefusesWhenDeleteCheckRouteMissing(t *testing.T) {
	ctx := context.Background()
	api := &retireAPIServer{checkPlainStatus: http.StatusNotFound}
	server := httptest.NewServer(api)
	defer server.Close()
	set := retireTestSet("cube-node-node-a", "node-a")
	client := fake.NewSimpleClientset(set)
	ctrl := &controller{client: client, namespace: "test"}
	err := ctrl.retire(ctx, set, retireTestNode("node-a", true), "none", settings{OpsEndpoint: server.URL})
	if err == nil {
		t.Fatal("a missing delete-check route must fail closed, not skip the gate")
	}
	if got := *getRetireSet(t, ctrl, set.Name).Spec.Replicas; got != 1 {
		t.Fatalf("replicas = %d, want 1", got)
	}
	checkCalls, isolateCalls, deleteCalls := api.snapshot()
	if checkCalls != 1 || isolateCalls != 0 || deleteCalls != 0 {
		t.Fatalf("calls check=%d isolate=%d delete=%d, want 1/0/0", checkCalls, isolateCalls, deleteCalls)
	}
}

func TestRetireRetriesNodeDeleteOnTransientFailure(t *testing.T) {
	ctx := context.Background()
	api := &retireAPIServer{deleteStatus: http.StatusBadGateway}
	server := httptest.NewServer(api)
	defer server.Close()
	set := retireTestSet("cube-node-node-a", "node-a")
	set.Spec.Replicas = ptr.To[int32](0)
	client := fake.NewSimpleClientset(set)
	ctrl := &controller{client: client, namespace: "test"}
	node := retireTestNode("node-a", true)
	options := settings{OpsEndpoint: server.URL}

	if err := ctrl.retire(ctx, set, node, "none", options); err == nil {
		t.Fatal("expected transient deleteNode failure to keep the StatefulSet")
	}
	if got := *getRetireSet(t, ctrl, set.Name).Spec.Replicas; got != 0 {
		t.Fatalf("replicas = %d, want 0", got)
	}
	api.setDeleteStatus(http.StatusOK)
	if err := ctrl.retire(ctx, getRetireSet(t, ctrl, set.Name), node, "none", options); err != nil {
		t.Fatalf("retry retire: %v", err)
	}
	_, _, deleteCalls := api.snapshot()
	if deleteCalls != 2 {
		t.Fatalf("delete calls = %d, want 2", deleteCalls)
	}
	if _, err := client.AppsV1().StatefulSets("test").Get(ctx, set.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("StatefulSet should be deleted on retry, got %v", err)
	}
}

func TestRetireConflictStillDeletesStatefulSet(t *testing.T) {
	ctx := context.Background()
	api := &retireAPIServer{deleteStatus: http.StatusConflict}
	server := httptest.NewServer(api)
	defer server.Close()
	set := retireTestSet("cube-node-node-a", "node-a")
	set.Spec.Replicas = ptr.To[int32](0)
	client := fake.NewSimpleClientset(set)
	ctrl := &controller{client: client, namespace: "test"}
	if err := ctrl.retire(ctx, set, retireTestNode("node-a", true), "none", settings{OpsEndpoint: server.URL}); err != nil {
		t.Fatalf("409 must not block StatefulSet cleanup: %v", err)
	}
	if _, _, deleteCalls := api.snapshot(); deleteCalls != 1 {
		t.Fatalf("delete calls = %d, want 1", deleteCalls)
	}
	if _, err := client.AppsV1().StatefulSets("test").Get(ctx, set.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("StatefulSet should be deleted, got %v", err)
	}
}

func TestRetireWithoutOpsEndpointKeepsLegacyBehavior(t *testing.T) {
	ctx := context.Background()
	set := retireTestSet("cube-node-node-a", "node-a")
	client := fake.NewSimpleClientset(set)
	ctrl := &controller{client: client, namespace: "test"}
	if err := ctrl.retire(ctx, set, retireTestNode("node-a", true), "none", settings{}); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if got := *getRetireSet(t, ctrl, set.Name).Spec.Replicas; got != 0 {
		t.Fatalf("replicas = %d, want 0", got)
	}
}
