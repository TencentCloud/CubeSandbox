// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

func staleNode(id string) *model.NodeSnapshot {
	now := time.Now().Add(-10 * time.Minute)
	return &model.NodeSnapshot{NodeID: id, HostIP: id, HeartbeatTime: now, HeartbeatReceivedAt: now}
}

func newTestWatcher(nodes []*model.NodeSnapshot, recs ...*Record) (*Watcher, *fakeDispStore, *fakeNodeView, *fakeMaster) {
	st := &fakeDispStore{rows: map[string]*Record{}}
	for _, rec := range recs {
		cp := *rec
		st.rows[rec.NodeID] = &cp
	}
	nv := &fakeNodeView{nodes: nodes, labels: map[string]map[string]string{}}
	mc := &fakeMaster{}
	w := NewWatcher(st, nv, nil, mc, config.NodeDownWatcherConfig{DownGrace: time.Minute}, nil)
	w.startedAt = time.Now().Add(-time.Hour)
	return w, st, nv, mc
}

func countEvents(events []postedEvent, typ string) int {
	n := 0
	for _, e := range events {
		if e.eventType == typ {
			n++
		}
	}
	return n
}

// TestWatcherMassSuppressesNewDownsAndEmitsOnce: a partition must not create
// rows for newly-down nodes, and the aggregate alert is emitted once per
// incident rather than every tick.
func TestWatcherMassSuppressesNewDownsAndEmitsOnce(t *testing.T) {
	nodes := make([]*model.NodeSnapshot, 0, 5)
	for i := 0; i < 5; i++ {
		nodes = append(nodes, staleNode(fmt.Sprintf("n%d", i)))
	}
	w, st, nv, mc := newTestWatcher(nodes)

	for i := 0; i < 2; i++ {
		if err := w.tick(context.Background()); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
	if len(st.rows) != 0 {
		t.Fatalf("mass guard created rows: %+v", st.rows)
	}
	if len(nv.scheduling) != 0 {
		t.Fatalf("mass guard isolated nodes: %v", nv.scheduling)
	}
	if got := countEvents(mc.events, EventMassUnreachable); got != 1 {
		t.Fatalf("mass events = %d, want 1", got)
	}
	if mc.events[0].incidentID == "" {
		t.Fatal("mass event has no deterministic incident id")
	}
}

// TestWatcherMassAppliesExistingRowDecisions: the guard suppresses only NEW
// down transitions; an existing down row still gets its repeat alert applied.
func TestWatcherMassAppliesExistingRowDecisions(t *testing.T) {
	nodes := make([]*model.NodeSnapshot, 0, 6)
	for i := 0; i < 5; i++ {
		nodes = append(nodes, staleNode(fmt.Sprintf("n%d", i)))
	}
	nodes = append(nodes, staleNode("existing"))
	nodes = append(nodes, freshNode("recovering"))

	old := time.Now().Add(-2 * time.Hour)
	existing := &Record{NodeID: "existing", State: StateDown, Since: time.Now().Add(-time.Hour), IncidentID: "inc-existing", LastAlertAt: &old, Version: 1}
	recovering := &Record{NodeID: "recovering", State: StateDown, Since: time.Now().Add(-time.Hour), IncidentID: "inc-recovering", Version: 1}
	w, st, nv, mc := newTestWatcher(nodes, existing, recovering)

	if err := w.tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	got := st.rows["existing"]
	if got == nil {
		t.Fatal("existing down row disappeared")
	}
	if got.LastAlertAt == nil || time.Since(*got.LastAlertAt) > time.Minute {
		t.Fatalf("existing row repeat alert was not applied: %+v", got)
	}
	if nv.labels["existing"][LabelDisposition] != StateDown {
		t.Fatalf("existing row label = %q, want down", nv.labels["existing"][LabelDisposition])
	}
	// A returned down row must still be promoted to reconciling during a mass
	// event: only NEW down transitions are suppressed.
	if rec := st.rows["recovering"]; rec == nil || rec.State != StateReconciling {
		t.Fatalf("reconciling transition was suppressed during mass event: %+v", rec)
	}
	if nv.labels["recovering"][LabelDisposition] != StateReconciling {
		t.Fatalf("recovering label = %q, want reconciling", nv.labels["recovering"][LabelDisposition])
	}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("n%d", i)
		if st.rows[id] != nil {
			t.Fatalf("new down node %s was persisted during mass suppression", id)
		}
	}
	if got := countEvents(mc.events, EventDown); got != 1 {
		t.Fatalf("node down events = %d, want 1 (only the existing row)", got)
	}
}

// TestWatcherReconcileMirrorRepairsSteadyState: when Evaluate returns no
// decision (reconciling with a fresh heartbeat), a stale/missing label is
// still repaired from the persisted record.
func TestWatcherReconcileMirrorRepairsSteadyState(t *testing.T) {
	node := freshNode("n1")
	rec := &Record{NodeID: "n1", State: StateReconciling, Since: time.Now(), Version: 1}
	w, _, nv, _ := newTestWatcher([]*model.NodeSnapshot{node}, rec)

	// First tick: the mirror write fails, so the label is still stale.
	nv.labelErr = errors.New("db unavailable")
	if err := w.tick(context.Background()); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if got := nv.labels["n1"][LabelDisposition]; got != "" {
		t.Fatalf("label = %q, want still empty after failed mirror", got)
	}

	// Next tick: Evaluate produced no decision again, but the mirror retry
	// repairs the label from the persisted record.
	nv.labelErr = nil
	if err := w.tick(context.Background()); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if got := nv.labels["n1"][LabelDisposition]; got != StateReconciling {
		t.Fatalf("label = %q, want %q", got, StateReconciling)
	}
}

// TestWatcherAffectedTimeoutReleasesLock: a hung CubeMaster summary call is
// bounded, so the advisory lock is released instead of stalling the watcher.
func TestWatcherAffectedTimeoutReleasesLock(t *testing.T) {
	w, _, _, mc := newTestWatcher([]*model.NodeSnapshot{staleNode("n1")})
	mc.summaryBlock = true

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- w.tick(context.Background())
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tick: %v", err)
		}
	case <-time.After(affectedTimeout + 3*time.Second):
		t.Fatalf("tick did not return within %v; affected lookup held the lock", affectedTimeout+3*time.Second)
	}
	if elapsed := time.Since(start); elapsed < affectedTimeout {
		t.Fatalf("affected lookup returned too early (%v), test did not exercise the timeout", elapsed)
	}
}
