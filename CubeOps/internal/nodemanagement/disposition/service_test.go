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

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	nodesvc "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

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

type fakeMaster struct {
	evacuateCalls []map[string]any
	destroyCalls  []map[string]any
}

func (f *fakeMaster) EvacuateNode(_ context.Context, _ string, body interface{}) (json.RawMessage, error) {
	m, _ := body.(map[string]any)
	f.evacuateCalls = append(f.evacuateCalls, m)
	return json.RawMessage(`{"succeeded":1,"failed":0,"skipped":0}`), nil
}

func (f *fakeMaster) DestroyNodeSandboxes(_ context.Context, _ string, body interface{}) (json.RawMessage, error) {
	m, _ := body.(map[string]any)
	f.destroyCalls = append(f.destroyCalls, m)
	return json.RawMessage(`{"succeeded":2,"failed":1}`), nil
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

func staleNode(id string) *model.NodeSnapshot {
	n := freshNode(id)
	n.HeartbeatReceivedAt = time.Now().Add(-time.Minute)
	n.HeartbeatTime = n.HeartbeatReceivedAt
	return n
}

func downNode(id string) *model.NodeSnapshot {
	n := freshNode(id)
	n.Labels = map[string]string{LabelDisposition: StateDown}
	n.SchedulingDisabled = true
	return n
}

func newService(nodes ...*model.NodeSnapshot) (*Service, *fakeNodeView, *fakeMaster) {
	view := &fakeNodeView{nodes: nodes, labels: map[string]map[string]string{}}
	mc := &fakeMaster{}
	return NewService(view, mc), view, mc
}

func TestRecoveryCheckReadiness(t *testing.T) {
	ctx := context.Background()

	t.Run("fresh heartbeat without ownership condition is ready", func(t *testing.T) {
		svc, _, _ := newService(freshNode("node-a"))
		check, err := svc.RecoveryCheck(ctx, "node-a")
		if err != nil {
			t.Fatal(err)
		}
		if !check.Ready || !check.HeartbeatFresh || check.Disposition != "" {
			t.Fatalf("check = %+v", check)
		}
		found := false
		for _, c := range check.Checks {
			if c == "ownership_condition_missing" {
				found = true
			}
		}
		if !found {
			t.Fatalf("checks = %v", check.Checks)
		}
	})

	t.Run("expired heartbeat is never ready", func(t *testing.T) {
		n := freshNode("node-a")
		n.HeartbeatReceivedAt = time.Now().Add(-2 * nodesvc.MetadataTimeout())
		n.HeartbeatTime = n.HeartbeatReceivedAt
		svc, _, _ := newService(n)
		check, err := svc.RecoveryCheck(ctx, "node-a")
		if err != nil {
			t.Fatal(err)
		}
		if check.Ready || check.HeartbeatFresh {
			t.Fatalf("check = %+v", check)
		}
	})

	t.Run("ownership pending blocks readiness", func(t *testing.T) {
		n := downNode("node-a")
		n.Conditions = []model.NodeCondition{{Type: "OwnershipReconciled", Status: "False"}}
		svc, _, _ := newService(n)
		check, err := svc.RecoveryCheck(ctx, "node-a")
		if err != nil {
			t.Fatal(err)
		}
		if check.Ready || !check.OwnershipKnown || check.OwnershipReconciled {
			t.Fatalf("check = %+v", check)
		}
		if check.Disposition != StateDown {
			t.Fatalf("disposition = %q", check.Disposition)
		}
	})

	t.Run("unknown node", func(t *testing.T) {
		svc, _, _ := newService()
		if _, err := svc.RecoveryCheck(ctx, "node-x"); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestMarkDownWritesLabelAndDisablesScheduling(t *testing.T) {
	ctx := context.Background()
	svc, view, _ := newService(staleNode("node-a"))

	result, err := svc.MarkDown(ctx, "node-a", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if result.State != StateDown || result.NodeID != "node-a" {
		t.Fatalf("result = %+v", result)
	}
	if view.labels["node-a"][LabelDisposition] != StateDown {
		t.Fatalf("labels = %+v", view.labels)
	}
	if len(view.scheduling) != 1 || view.scheduling[0] != true {
		t.Fatalf("scheduling = %v", view.scheduling)
	}
	if len(view.ops) != 1 || view.ops[0] != model.OpMarkDown {
		t.Fatalf("ops = %v", view.ops)
	}

	// Idempotent: a second mark-down rewrites the same label and does not
	// cordon a node that is already cordoned.
	if _, err := svc.MarkDown(ctx, "node-a", "alice"); err != nil {
		t.Fatal(err)
	}
	if len(view.scheduling) != 1 {
		t.Fatalf("scheduling calls = %v", view.scheduling)
	}
	if _, err := svc.MarkDown(ctx, "missing", "alice"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestMarkDownRejectsHealthyNodeUnlessAlreadyDown(t *testing.T) {
	ctx := context.Background()
	svc, view, _ := newService(freshNode("node-a"))
	if _, err := svc.MarkDown(ctx, "node-a", "alice"); !errors.Is(err, ErrNodeHealthy) {
		t.Fatalf("healthy node err = %v", err)
	}
	if len(view.labelWrites) != 0 || len(view.scheduling) != 0 {
		t.Fatalf("healthy node must not be touched: labels=%v scheduling=%v", view.labelWrites, view.scheduling)
	}

	// A node that is already down stays idempotent even if its heartbeat came
	// back: the operator is re-asserting the existing state.
	n := downNode("node-b")
	svc, view, _ = newService(n)
	if _, err := svc.MarkDown(ctx, "node-b", "alice"); err != nil {
		t.Fatalf("already-down err = %v", err)
	}
	if len(view.scheduling) != 0 {
		t.Fatalf("already cordoned node must not be cordoned again: %v", view.scheduling)
	}
}

func TestRecoverPreconditions(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy node is not down", func(t *testing.T) {
		svc, _, _ := newService(freshNode("node-a"))
		if _, err := svc.Recover(ctx, "node-a", "alice"); !errors.Is(err, ErrNotDown) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("down node with stale heartbeat", func(t *testing.T) {
		n := downNode("node-a")
		n.HeartbeatReceivedAt = time.Now().Add(-2 * nodesvc.MetadataTimeout())
		n.HeartbeatTime = n.HeartbeatReceivedAt
		svc, _, _ := newService(n)
		if _, err := svc.Recover(ctx, "node-a", "alice"); !errors.Is(err, ErrHeartbeatNotFresh) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("down node with ownership pending", func(t *testing.T) {
		n := downNode("node-a")
		n.Conditions = []model.NodeCondition{{Type: "OwnershipReconciled", Status: "False"}}
		svc, _, _ := newService(n)
		if _, err := svc.Recover(ctx, "node-a", "alice"); !errors.Is(err, ErrOwnershipPending) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("ready down node clears the label", func(t *testing.T) {
		n := downNode("node-a")
		n.Conditions = []model.NodeCondition{{Type: "OwnershipReconciled", Status: "True"}}
		svc, view, _ := newService(n)
		check, err := svc.Recover(ctx, "node-a", "alice")
		if err != nil {
			t.Fatal(err)
		}
		if check.Disposition != "" {
			t.Fatalf("disposition = %q", check.Disposition)
		}
		if _, ok := view.labels["node-a"][LabelDisposition]; ok {
			t.Fatalf("label still present: %+v", view.labels)
		}
		if len(view.ops) != 1 || view.ops[0] != model.OpRecover {
			t.Fatalf("ops = %v", view.ops)
		}
		// Recovery never deletes sandboxes or re-enables scheduling.
		if len(view.scheduling) != 0 {
			t.Fatalf("scheduling = %v", view.scheduling)
		}
	})
}

func TestMarkDownLabelErrorIsReturned(t *testing.T) {
	svc, view, _ := newService(staleNode("node-a"))
	view.labelErr = errors.New("store down")
	if _, err := svc.MarkDown(context.Background(), "node-a", "alice"); err == nil {
		t.Fatal("expected error")
	}
}

func TestEvacuateRequiresConfirmation(t *testing.T) {
	ctx := context.Background()
	svc, view, mc := newService(downNode("node-a"))

	if _, err := svc.Evacuate(ctx, "node-a", "alice", EvacuateOptions{SandboxIDs: []string{"sb"}}); !errors.Is(err, ErrConfirmRequired) {
		t.Fatalf("err = %v", err)
	}
	if len(mc.evacuateCalls) != 0 {
		t.Fatalf("evacuation ran without confirmation: %+v", mc.evacuateCalls)
	}

	if _, err := svc.Evacuate(ctx, "node-a", "alice", EvacuateOptions{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if len(view.ops) != 0 {
		t.Fatalf("dry run must not be audited as an action: %v", view.ops)
	}

	if _, err := svc.Evacuate(ctx, "node-a", "alice", EvacuateOptions{ConfirmNodeID: "node-a"}); err != nil {
		t.Fatal(err)
	}
	if len(mc.evacuateCalls) != 2 || mc.evacuateCalls[1]["dry_run"] != false {
		t.Fatalf("evacuate calls = %+v", mc.evacuateCalls)
	}
	if len(view.ops) != 1 || view.ops[0] != model.OpEvacuate {
		t.Fatalf("ops = %v", view.ops)
	}
}

func TestDestroySandboxesForwardsAndAudits(t *testing.T) {
	svc, view, mc := newService(downNode("node-a"))
	raw, err := svc.DestroySandboxes(context.Background(), "node-a", "alice", []string{"no_restart"}, []string{"sb-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(mc.destroyCalls) != 1 {
		t.Fatalf("destroy calls = %+v", mc.destroyCalls)
	}
	var parsed struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Succeeded != 2 || parsed.Failed != 1 {
		t.Fatalf("parsed = %+v", parsed)
	}
	if len(view.ops) != 1 || view.ops[0] != model.OpDestroySandboxes {
		t.Fatalf("ops = %v", view.ops)
	}
}
