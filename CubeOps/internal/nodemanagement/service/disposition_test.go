// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

type fakeDispositionMaster struct {
	evacuateCalls []map[string]any
	destroyCalls  []map[string]any
}

func (f *fakeDispositionMaster) EvacuateNode(_ context.Context, _ string, body interface{}) (json.RawMessage, error) {
	m, _ := body.(map[string]any)
	f.evacuateCalls = append(f.evacuateCalls, m)
	return json.RawMessage(`{"succeeded":1,"failed":0,"skipped":0}`), nil
}

func (f *fakeDispositionMaster) DestroyNodeSandboxes(_ context.Context, _ string, body interface{}) (json.RawMessage, error) {
	m, _ := body.(map[string]any)
	f.destroyCalls = append(f.destroyCalls, m)
	return json.RawMessage(`{"succeeded":2,"failed":1}`), nil
}

func newDispositionService(t *testing.T) (*service.NodeService, *fakeNodeStore, *fakeDispositionMaster) {
	t.Helper()
	svc, fs := newTestService(t)
	mc := &fakeDispositionMaster{}
	svc.SetMasterDispositionClient(mc)
	return svc, fs, mc
}

func registerDispositionNode(t *testing.T, svc *service.NodeService, fs *fakeNodeStore, nodeID string, heartbeat time.Time) {
	t.Helper()
	ctx := context.Background()
	_, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: nodeID, HostIP: nodeID})
	if err != nil {
		t.Fatalf("register %s: %v", nodeID, err)
	}
	if err := fs.UpsertStatus(ctx, &store.NodeStatus{
		NodeID:                nodeID,
		HeartbeatUnix:         heartbeat.Unix(),
		HeartbeatReceivedUnix: heartbeat.Unix(),
		Healthy:               true,
	}); err != nil {
		t.Fatalf("status %s: %v", nodeID, err)
	}
}

func dispositionOps(fs *fakeNodeStore, nodeID string) []string {
	out := make([]string, 0, len(fs.ops))
	for _, op := range fs.ops {
		if op.NodeID == nodeID {
			out = append(out, op.Type)
		}
	}
	return out
}

func TestMarkNodeDownCordonsAndLabels(t *testing.T) {
	ctx := context.Background()
	svc, fs, _ := newDispositionService(t)
	registerDispositionNode(t, svc, fs, "node-a", time.Now().Add(-time.Minute))

	result, err := svc.MarkNodeDown(ctx, "node-a", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if result.State != service.DispositionStateDown || result.NodeID != "node-a" {
		t.Fatalf("result = %+v", result)
	}

	snap, err := svc.GetNode(ctx, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Labels[model.LabelDisposition] != service.DispositionStateDown {
		t.Fatalf("labels = %+v", snap.Labels)
	}
	if !snap.SchedulingDisabled {
		t.Fatal("node must be cordoned")
	}
	// Scheduling and disposition each audit once; the label write must not
	// add a third OpSetLabels row.
	got := dispositionOps(fs, "node-a")
	for _, op := range got {
		if op == model.OpSetLabels {
			t.Fatalf("unexpected OpSetLabels in %v", got)
		}
	}
	if len(got) != 2 || got[0] != model.OpIsolate || got[1] != model.OpMarkDown {
		t.Fatalf("ops = %v", got)
	}

	// Idempotent: a second mark-down neither re-cordons nor adds a label audit.
	if _, err := svc.MarkNodeDown(ctx, "node-a", "alice"); err != nil {
		t.Fatal(err)
	}
	if got := dispositionOps(fs, "node-a"); len(got) != 3 || got[2] != model.OpMarkDown {
		t.Fatalf("ops after repeat = %v", got)
	}

	if _, err := svc.MarkNodeDown(ctx, "missing", "alice"); !errors.Is(err, service.ErrNodeNotFound) {
		t.Fatalf("missing node err = %v", err)
	}
}

func TestMarkNodeDownRejectsFreshHeartbeat(t *testing.T) {
	ctx := context.Background()
	svc, fs, _ := newDispositionService(t)
	registerDispositionNode(t, svc, fs, "node-a", time.Now())

	if _, err := svc.MarkNodeDown(ctx, "node-a", "alice"); !errors.Is(err, service.ErrNodeHealthy) {
		t.Fatalf("healthy node err = %v", err)
	}
	if ops := dispositionOps(fs, "node-a"); len(ops) != 0 {
		t.Fatalf("healthy node must not be touched: %v", ops)
	}
}

func TestRecoverNodePreconditions(t *testing.T) {
	ctx := context.Background()

	t.Run("node is not down", func(t *testing.T) {
		svc, fs, _ := newDispositionService(t)
		registerDispositionNode(t, svc, fs, "node-a", time.Now())
		if _, err := svc.RecoverNode(ctx, "node-a", "alice"); !errors.Is(err, service.ErrNotDown) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("down node with stale heartbeat", func(t *testing.T) {
		svc, fs, _ := newDispositionService(t)
		registerDispositionNode(t, svc, fs, "node-a", time.Now().Add(-time.Minute))
		if _, err := svc.MarkNodeDown(ctx, "node-a", "alice"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RecoverNode(ctx, "node-a", "alice"); !errors.Is(err, service.ErrHeartbeatNotFresh) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("ready down node clears the label", func(t *testing.T) {
		svc, fs, _ := newDispositionService(t)
		registerDispositionNode(t, svc, fs, "node-a", time.Now().Add(-time.Minute))
		if _, err := svc.MarkNodeDown(ctx, "node-a", "alice"); err != nil {
			t.Fatal(err)
		}
		// The cubelet came back: a fresh heartbeat makes recovery legal.
		if err := fs.UpsertStatus(ctx, &store.NodeStatus{
			NodeID:                "node-a",
			HeartbeatUnix:         time.Now().Unix(),
			HeartbeatReceivedUnix: time.Now().Unix(),
			Healthy:               true,
		}); err != nil {
			t.Fatal(err)
		}

		result, err := svc.RecoverNode(ctx, "node-a", "alice")
		if err != nil {
			t.Fatal(err)
		}
		if result.State != service.DispositionStateHealthy {
			t.Fatalf("result = %+v", result)
		}
		snap, err := svc.GetNode(ctx, "node-a")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := snap.Labels[model.LabelDisposition]; ok {
			t.Fatalf("label still present: %+v", snap.Labels)
		}
		// Recovery leaves the cordon in place.
		if !snap.SchedulingDisabled {
			t.Fatal("recovery must not uncordon")
		}
		if ops := dispositionOps(fs, "node-a"); ops[len(ops)-1] != model.OpRecover {
			t.Fatalf("ops = %v", ops)
		}
	})
}

func TestEvacuateNodeRequiresConfirmation(t *testing.T) {
	ctx := context.Background()
	svc, fs, mc := newDispositionService(t)
	registerDispositionNode(t, svc, fs, "node-a", time.Now().Add(-time.Minute))

	if _, err := svc.EvacuateNode(ctx, "node-a", "alice", service.EvacuateNodeOptions{
		SandboxIDs: []string{"sb"},
	}); !errors.Is(err, service.ErrConfirmRequired) {
		t.Fatalf("err = %v", err)
	}
	if len(mc.evacuateCalls) != 0 {
		t.Fatalf("evacuation ran without confirmation: %+v", mc.evacuateCalls)
	}

	if _, err := svc.EvacuateNode(ctx, "node-a", "alice", service.EvacuateNodeOptions{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if ops := dispositionOps(fs, "node-a"); len(ops) != 0 {
		t.Fatalf("dry run must not be audited as an action: %v", ops)
	}

	if _, err := svc.EvacuateNode(ctx, "node-a", "alice", service.EvacuateNodeOptions{ConfirmNodeID: "node-a"}); err != nil {
		t.Fatal(err)
	}
	if len(mc.evacuateCalls) != 2 || mc.evacuateCalls[1]["dry_run"] != false {
		t.Fatalf("evacuate calls = %+v", mc.evacuateCalls)
	}
	if ops := dispositionOps(fs, "node-a"); len(ops) != 1 || ops[0] != model.OpEvacuate {
		t.Fatalf("ops = %v", ops)
	}
}

func TestDestroyNodeSandboxesForwardsAndAudits(t *testing.T) {
	svc, fs, mc := newDispositionService(t)
	raw, err := svc.DestroyNodeSandboxes(context.Background(), "node-a", "alice", []string{"sb-1"})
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
	if ops := dispositionOps(fs, "node-a"); len(ops) != 1 || ops[0] != model.OpDestroySandboxes {
		t.Fatalf("ops = %v", ops)
	}
}
