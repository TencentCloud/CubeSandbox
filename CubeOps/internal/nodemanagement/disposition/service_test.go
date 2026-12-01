// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

func TestMarkDownAllowed(t *testing.T) {
	cases := map[string]bool{
		StateDown:        true,
		StateCubeletDown: true,
		"":               false,
		"healthy":        false,
		StateReconciling: false,
	}
	for state, want := range cases {
		if got := markDownAllowed(state); got != want {
			t.Fatalf("markDownAllowed(%q) = %v, want %v", state, got, want)
		}
	}
}

type fakeDispStore struct {
	rows map[string]*Record
}

func (f *fakeDispStore) Get(_ context.Context, nodeID string) (*Record, error) {
	r, ok := f.rows[nodeID]
	if !ok {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (f *fakeDispStore) Put(_ context.Context, rec *Record, prevVersion int64) (bool, error) {
	cur := f.rows[rec.NodeID]
	if prevVersion < 0 {
		if cur != nil {
			return false, nil
		}
		cp := *rec
		cp.Version = 1
		f.rows[rec.NodeID] = &cp
		rec.Version = 1
		return true, nil
	}
	if cur == nil || cur.Version != prevVersion {
		return false, nil
	}
	cp := *rec
	cp.Version = prevVersion + 1
	f.rows[rec.NodeID] = &cp
	rec.Version = cp.Version
	return true, nil
}

func (f *fakeDispStore) Delete(_ context.Context, nodeID string, prevVersion int64) (bool, error) {
	cur := f.rows[nodeID]
	if cur == nil || cur.Version != prevVersion {
		return false, nil
	}
	delete(f.rows, nodeID)
	return true, nil
}

func (f *fakeDispStore) List(_ context.Context) ([]Record, error) {
	out := make([]Record, 0, len(f.rows))
	for _, r := range f.rows {
		out = append(out, *r)
	}
	return out, nil
}

type labelWrite struct {
	nodeID string
	key    string
	value  string
}

type fakeNodeView struct {
	nodes       []*model.NodeSnapshot
	labels      map[string]map[string]string
	ops         []string
	scheduling  []bool
	labelWrites []labelWrite
	labelErr    error
}

func (f *fakeNodeView) ListNodes(context.Context) ([]*model.NodeSnapshot, error) { return f.nodes, nil }

func (f *fakeNodeView) UpdateControlPlaneLabel(_ context.Context, nodeID, key, value, _ string) error {
	if f.labelErr != nil {
		return f.labelErr
	}
	if f.labels == nil {
		f.labels = map[string]map[string]string{}
	}
	if f.labels[nodeID] == nil {
		f.labels[nodeID] = map[string]string{}
	}
	f.labelWrites = append(f.labelWrites, labelWrite{nodeID: nodeID, key: key, value: value})
	if value == "" {
		delete(f.labels[nodeID], key)
		return nil
	}
	f.labels[nodeID][key] = value
	return nil
}

func (f *fakeNodeView) SetNodeSchedulingDisabled(_ context.Context, nodeID string, disabled bool, _, _ string) (*model.NodeSnapshot, error) {
	f.scheduling = append(f.scheduling, disabled)
	for _, n := range f.nodes {
		if n.NodeID == nodeID {
			n.SchedulingDisabled = disabled
			return n, nil
		}
	}
	return &model.NodeSnapshot{NodeID: nodeID, SchedulingDisabled: disabled}, nil
}

func (f *fakeNodeView) RecordOperation(_ context.Context, _ string, opType, _, _ string) error {
	f.ops = append(f.ops, opType)
	return nil
}

type sandboxEntry struct {
	SandboxID    string `json:"sandbox_id"`
	Group        string `json:"group"`
	RestartState string `json:"restart_state,omitempty"`
}

type purgeCall struct {
	nodeID string
	force  bool
}

type postedEvent struct {
	nodeID     string
	incidentID string
	eventType  string
	data       map[string]any
}

type fakeMaster struct {
	inventory    []sandboxEntry
	inventoryErr error
	deleteErr    map[string]error
	deleteCalls  []string
	onDelete     func(sandboxID string)
	purgeCalls   []purgeCall
	purgeErr     error
	events       []postedEvent
	summary      json.RawMessage
	summaryErr   error
	summaryBlock bool
}

func (f *fakeMaster) NodeSandboxes(context.Context, string) (json.RawMessage, error) {
	if f.inventoryErr != nil {
		return nil, f.inventoryErr
	}
	return json.Marshal(map[string]any{"sandboxes": f.inventory})
}

func (f *fakeMaster) NodeSandboxesSummary(ctx context.Context, _ string) (json.RawMessage, error) {
	if f.summaryBlock {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.summaryErr != nil {
		return nil, f.summaryErr
	}
	if f.summary != nil {
		return f.summary, nil
	}
	return json.RawMessage(`{"summary":{"total":1}}`), nil
}

func (f *fakeMaster) DeleteSandbox(_ context.Context, body interface{}) (json.RawMessage, error) {
	m, _ := body.(map[string]any)
	id, _ := m["sandbox_id"].(string)
	if f.onDelete != nil {
		f.onDelete(id)
	}
	f.deleteCalls = append(f.deleteCalls, id)
	if err := f.deleteErr[id]; err != nil {
		return nil, err
	}
	return json.RawMessage(`{"ret":{"ret_code":200}}`), nil
}

func (f *fakeMaster) PurgeNode(_ context.Context, nodeID string, force bool) (json.RawMessage, error) {
	f.purgeCalls = append(f.purgeCalls, purgeCall{nodeID: nodeID, force: force})
	if f.purgeErr != nil {
		return nil, f.purgeErr
	}
	return json.RawMessage(`{"ret":{"ret_code":200}}`), nil
}

func (f *fakeMaster) EvacuateNode(context.Context, string, interface{}) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (f *fakeMaster) DestroyNodeSandboxes(context.Context, string, interface{}) (json.RawMessage, error) {
	return json.RawMessage(`{"succeeded":0,"failed":0}`), nil
}

func (f *fakeMaster) PostNodeEvent(_ context.Context, payload []byte) error {
	var env struct {
		Type   string `json:"type"`
		NodeID string `json:"node_id"`
		Data   struct {
			IncidentID string `json:"incident_id"`
		} `json:"event_data"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return err
	}
	var raw map[string]any
	_ = json.Unmarshal(payload, &raw)
	data, _ := raw["event_data"].(map[string]any)
	f.events = append(f.events, postedEvent{nodeID: env.NodeID, incidentID: env.Data.IncidentID, eventType: env.Type, data: data})
	return nil
}

func freshNode(id string) *model.NodeSnapshot {
	now := time.Now()
	return &model.NodeSnapshot{
		NodeID:              id,
		HostIP:              id,
		HeartbeatTime:       now,
		HeartbeatReceivedAt: now,
	}
}

func reconciling(nodeID string, since time.Duration) *Record {
	return &Record{NodeID: nodeID, State: StateReconciling, Since: time.Now().Add(-since), Version: 1}
}

func newServiceWith(recs ...*Record) (*Service, *fakeDispStore, *fakeNodeView, *fakeMaster) {
	st := &fakeDispStore{rows: map[string]*Record{}}
	for _, rec := range recs {
		cp := *rec
		st.rows[rec.NodeID] = &cp
	}
	nodes := &fakeNodeView{labels: map[string]map[string]string{}}
	mc := &fakeMaster{}
	return &Service{store: st, nodes: nodes, mc: mc, cfg: config.NodeDownWatcherConfig{}}, st, nodes, mc
}

// TestRecoverRejectsNonReconciling pins the precondition: only a node in the
// reconciling state, stable for the window and ownership-reconciled, may be
// recovered. No sandbox is ever deleted for a rejected request.
func TestRecoverRejectsNonReconciling(t *testing.T) {
	oldHeartbeat := freshNode("node-a")
	oldHeartbeat.HeartbeatReceivedAt = time.Now().Add(-2 * time.Minute)
	oldHeartbeat.HeartbeatTime = oldHeartbeat.HeartbeatReceivedAt

	ownershipPending := freshNode("node-a")
	ownershipPending.Conditions = []model.NodeCondition{{Type: "OwnershipReconciled", Status: "False"}}

	cases := []struct {
		name string
		rec  *Record
		node *model.NodeSnapshot
		want error
	}{
		{"no disposition row", nil, freshNode("node-a"), ErrNotRecovering},
		{"cubelet_down", &Record{NodeID: "node-a", State: StateCubeletDown, Since: time.Now(), Version: 1}, freshNode("node-a"), ErrNotRecovering},
		{"down not yet reconciling", &Record{NodeID: "node-a", State: StateDown, Since: time.Now(), Version: 1}, freshNode("node-a"), ErrNotRecovering},
		{"stale heartbeat", reconciling("node-a", 2*time.Minute), oldHeartbeat, ErrHeartbeatNotStable},
		{"inside stable window", reconciling("node-a", 30*time.Second), freshNode("node-a"), ErrHeartbeatNotStable},
		{"ownership pending", reconciling("node-a", 61*time.Second), ownershipPending, ErrOwnershipPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recs []*Record
			if tc.rec != nil {
				recs = append(recs, tc.rec)
			}
			svc, st, nodes, mc := newServiceWith(recs...)
			nodes.nodes = []*model.NodeSnapshot{tc.node}
			if tc.rec != nil {
				nodes.labels[tc.node.NodeID] = map[string]string{LabelDisposition: tc.rec.State}
			}
			mc.inventory = []sandboxEntry{{SandboxID: "sb-1", Group: "no_restart", RestartState: "Succeeded"}}

			_, err := svc.Recover(context.Background(), tc.node.NodeID, "alice", RecoverOptions{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Recover error = %v, want %v", err, tc.want)
			}
			if len(mc.deleteCalls) != 0 {
				t.Fatalf("rejected recovery deleted sandboxes: %v", mc.deleteCalls)
			}
			if tc.rec != nil {
				if got := st.rows[tc.node.NodeID]; got == nil || got.State != tc.rec.State {
					t.Fatalf("rejected recovery changed disposition: %+v", got)
				}
				if got := nodes.labels[tc.node.NodeID][LabelDisposition]; got != tc.rec.State {
					t.Fatalf("rejected recovery changed label: %q", got)
				}
			}
		})
	}
}

// TestRecoveryCheckStableWindow: a fresh heartbeat alone is not stability;
// only a reconciling row that has aged past 60s is stable/ready.
func TestRecoveryCheckStableWindow(t *testing.T) {
	cases := []struct {
		name       string
		rec        *Record
		node       *model.NodeSnapshot
		wantStable bool
		wantReady  bool
	}{
		{"reconciling past window", reconciling("node-a", 61*time.Second), freshNode("node-a"), true, true},
		{"reconciling inside window", reconciling("node-a", 30*time.Second), freshNode("node-a"), false, false},
		{"down with fresh heartbeat", &Record{NodeID: "node-a", State: StateDown, Since: time.Now(), Version: 1}, freshNode("node-a"), false, false},
		{"no row with fresh heartbeat", nil, freshNode("node-a"), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recs []*Record
			if tc.rec != nil {
				recs = append(recs, tc.rec)
			}
			svc, _, nodes, _ := newServiceWith(recs...)
			nodes.nodes = []*model.NodeSnapshot{tc.node}

			check, err := svc.RecoveryCheck(context.Background(), "node-a")
			if err != nil {
				t.Fatalf("RecoveryCheck: %v", err)
			}
			if check.Stable != tc.wantStable {
				t.Fatalf("Stable = %v, want %v (check=%+v)", check.Stable, tc.wantStable, check)
			}
			if check.Ready != tc.wantReady {
				t.Fatalf("Ready = %v, want %v (check=%+v)", check.Ready, tc.wantReady, check)
			}
		})
	}
}

func errorSet(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// TestRecoverCleanupSemantics: the default skips Running no_restart sandboxes;
// force deletes them; keep_exited deletes nothing. The disposition label is
// cleared before any delete so CubeMaster takes the reachable-node path.
func TestRecoverCleanupSemantics(t *testing.T) {
	inventory := []sandboxEntry{
		{SandboxID: "sb-run", Group: "no_restart", RestartState: "Running"},
		{SandboxID: "sb-exit", Group: "no_restart", RestartState: "Succeeded"},
		{SandboxID: "sb-evac", Group: "evacuable_template"},
	}
	cases := []struct {
		name        string
		opts        RecoverOptions
		wantDeleted []string
		wantSkipped int
	}{
		{"default skips running", RecoverOptions{}, []string{"sb-exit"}, 1},
		{"force deletes running", RecoverOptions{Force: true}, []string{"sb-run", "sb-exit"}, 0},
		{"keep exited deletes nothing", RecoverOptions{KeepExited: true}, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := reconciling("node-a", 61*time.Second)
			rec.IsolatedByWatcher = true
			svc, st, nodes, mc := newServiceWith(rec)
			nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}
			nodes.labels["node-a"] = map[string]string{LabelDisposition: StateReconciling}
			mc.inventory = inventory

			labelClearedBeforeDelete := true
			mc.onDelete = func(string) {
				if nodes.labels["node-a"][LabelDisposition] != "" {
					labelClearedBeforeDelete = false
				}
			}

			check, err := svc.Recover(context.Background(), "node-a", "alice", tc.opts)
			if err != nil {
				t.Fatalf("Recover: %v", err)
			}
			if st.rows["node-a"] != nil {
				t.Fatalf("disposition row survived recovery: %+v", st.rows["node-a"])
			}
			if got := nodes.labels["node-a"][LabelDisposition]; got != "" {
				t.Fatalf("disposition label survived recovery: %q", got)
			}
			if !labelClearedBeforeDelete {
				t.Fatal("label was not cleared before sandbox deletion")
			}
			deleted := errorSet(mc.deleteCalls)
			if len(deleted) != len(tc.wantDeleted) {
				t.Fatalf("deleted = %v, want %v", mc.deleteCalls, tc.wantDeleted)
			}
			for _, id := range tc.wantDeleted {
				if !deleted[id] {
					t.Fatalf("deleted = %v, want %v", mc.deleteCalls, tc.wantDeleted)
				}
			}
			if !tc.opts.KeepExited {
				if check.Cleanup == nil {
					t.Fatal("expected cleanup result")
				}
				if check.Cleanup.Skipped != tc.wantSkipped {
					t.Fatalf("skipped = %d, want %d", check.Cleanup.Skipped, tc.wantSkipped)
				}
			} else if check.Cleanup != nil {
				t.Fatalf("keep_exited should not run cleanup: %+v", check.Cleanup)
			}
			// The watcher isolated this node, so recovery must undo it.
			if len(nodes.scheduling) != 1 || nodes.scheduling[0] != false {
				t.Fatalf("scheduling toggles = %v, want [false]", nodes.scheduling)
			}
		})
	}
}

func TestRecoverDoesNotUnisolateOperatorIsolation(t *testing.T) {
	rec := reconciling("node-a", 61*time.Second)
	rec.IsolatedByWatcher = false
	svc, _, nodes, _ := newServiceWith(rec)
	nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}
	if _, err := svc.Recover(context.Background(), "node-a", "alice", RecoverOptions{KeepExited: true}); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(nodes.scheduling) != 0 {
		t.Fatalf("operator isolation was undone: %v", nodes.scheduling)
	}
}

func TestRecoverReportsPerSandboxFailures(t *testing.T) {
	rec := reconciling("node-a", 61*time.Second)
	svc, st, nodes, mc := newServiceWith(rec)
	nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}
	mc.inventory = []sandboxEntry{
		{SandboxID: "sb-exit", Group: "no_restart", RestartState: "Succeeded"},
		{SandboxID: "sb-bad", Group: "no_restart", RestartState: "Failed"},
	}
	mc.deleteErr = map[string]error{"sb-bad": errors.New("cubelet refused")}

	check, err := svc.Recover(context.Background(), "node-a", "alice", RecoverOptions{})
	if err == nil {
		t.Fatal("expected aggregated cleanup error")
	}
	if check.Cleanup == nil || check.Cleanup.Failed != 1 || check.Cleanup.Deleted != 1 {
		t.Fatalf("cleanup = %+v, want 1 deleted / 1 failed", check.Cleanup)
	}
	if st.rows["node-a"] != nil {
		t.Fatal("disposition row should still be cleared on partial cleanup failure")
	}
}

// TestMarkDownForceCreatesRow: the mass-unreachable override must create a
// down row for a node with no disposition row.
func TestMarkDownForceCreatesRow(t *testing.T) {
	svc, st, nodes, _ := newServiceWith()
	nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}

	if _, err := svc.MarkDown(context.Background(), "node-a", "alice", false); !errors.Is(err, ErrNotDown) {
		t.Fatalf("MarkDown without force = %v, want ErrNotDown", err)
	}
	if len(st.rows) != 0 {
		t.Fatalf("non-force mark-down created a row: %+v", st.rows)
	}

	rec, err := svc.MarkDown(context.Background(), "node-a", "alice", true)
	if err != nil {
		t.Fatalf("force MarkDown: %v", err)
	}
	if rec.State != StateDown {
		t.Fatalf("state = %q, want down", rec.State)
	}
	if st.rows["node-a"] == nil || st.rows["node-a"].State != StateDown {
		t.Fatalf("row = %+v, want down", st.rows["node-a"])
	}
	if got := nodes.labels["node-a"][LabelDisposition]; got != StateDown {
		t.Fatalf("mirrored label = %q, want down", got)
	}
}

func TestMarkDownForceOverridesReconciling(t *testing.T) {
	svc, st, nodes, _ := newServiceWith(reconciling("node-a", 2*time.Minute))
	nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}
	rec, err := svc.MarkDown(context.Background(), "node-a", "alice", true)
	if err != nil {
		t.Fatalf("force MarkDown: %v", err)
	}
	if rec.State != StateDown || st.rows["node-a"].State != StateDown {
		t.Fatalf("force did not override reconciling: %+v", st.rows["node-a"])
	}
}

// TestMarkDownMirrorsDispositionLabel verifies that confirming a cubelet_down
// node as down updates the mirrored cube.ops/disposition label so CubeMaster
// accepts subsequent node-lost destroy/evacuate calls.
func TestMarkDownMirrorsDispositionLabel(t *testing.T) {
	st := &fakeDispStore{rows: map[string]*Record{
		"node-a": {NodeID: "node-a", State: StateCubeletDown, Since: time.Now(), Version: 1},
	}}
	nodes := &fakeNodeView{labels: map[string]map[string]string{
		"node-a": {LabelDisposition: StateCubeletDown},
	}}
	svc := &Service{store: st, nodes: nodes, cfg: config.NodeDownWatcherConfig{}}

	got, err := svc.MarkDown(context.Background(), "node-a", "alice", false)
	if err != nil {
		t.Fatalf("MarkDown: %v", err)
	}
	if got.State != StateDown {
		t.Fatalf("state=%q want %q", got.State, StateDown)
	}
	if lbl := nodes.labels["node-a"][LabelDisposition]; lbl != StateDown {
		t.Fatalf("mirrored label=%q want %q", lbl, StateDown)
	}
}

// TestOnNodeDeletedPurgerForce: purge runs for every deleted node, and force is
// used when the node is not a plain down/known-lost node.
func TestOnNodeDeletedPurgerForce(t *testing.T) {
	cases := []struct {
		name      string
		rec       *Record
		wantForce bool
	}{
		{"plain down", &Record{NodeID: "node-a", State: StateDown, Since: time.Now(), Version: 1}, false},
		{"reconciling", reconciling("node-a", time.Minute), true},
		{"no disposition row", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recs []*Record
			if tc.rec != nil {
				recs = append(recs, tc.rec)
			}
			svc, st, nodes, mc := newServiceWith(recs...)
			nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}
			if err := svc.OnNodeDeleted(context.Background(), "node-a"); err != nil {
				t.Fatalf("OnNodeDeleted: %v", err)
			}
			if len(mc.purgeCalls) != 1 {
				t.Fatalf("purge calls = %d, want 1", len(mc.purgeCalls))
			}
			if got := mc.purgeCalls[0].force; got != tc.wantForce {
				t.Fatalf("purge force = %v, want %v", got, tc.wantForce)
			}
			if st.rows["node-a"] != nil {
				t.Fatalf("disposition row survived purge: %+v", st.rows["node-a"])
			}
		})
	}
}

func TestOnNodeDeletedReturnsPurgeError(t *testing.T) {
	svc, _, nodes, mc := newServiceWith(reconciling("node-a", time.Minute))
	nodes.nodes = []*model.NodeSnapshot{freshNode("node-a")}
	mc.purgeErr = errors.New("cubemaster down")

	if err := svc.OnNodeDeleted(context.Background(), "node-a"); err == nil {
		t.Fatal("expected purge failure to abort node deletion")
	}
}
