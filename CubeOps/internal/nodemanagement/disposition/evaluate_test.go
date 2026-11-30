// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"encoding/json"
	"testing"
	"time"
)

func testThresholds() Thresholds {
	return Thresholds{
		FreshWindow:    15 * time.Second,
		DownGrace:      2 * time.Minute,
		RepeatInterval: time.Hour,
		AutoIsolate:    true,
	}
}

func TestEvaluateTransitions(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	oldAlert := now.Add(-2 * time.Hour)
	recentAlert := now.Add(-time.Minute)
	down := &Record{NodeID: "n1", State: StateDown, IncidentID: "inc-1", Version: 3, LastAlertAt: &recentAlert}
	downDue := &Record{NodeID: "n1", State: StateDown, IncidentID: "inc-1", Version: 3, LastAlertAt: &oldAlert}
	cubeletDown := &Record{NodeID: "n1", State: StateCubeletDown, IncidentID: "inc-2", Version: 2, LastAlertAt: &oldAlert}
	recentCubeletDown := &Record{NodeID: "n1", State: StateCubeletDown, IncidentID: "inc-2", Version: 2, LastAlertAt: &recentAlert}

	cases := []struct {
		name       string
		prev       *Record
		facts      Facts
		wantState  string
		wantAlert  string
		wantRepeat bool
		wantIsolat bool
	}{
		{"fresh/no state", nil, Facts{HeartbeatAge: time.Second, ReportedReady: true}, "", "", false, false},
		{"fresh/recovers down", down, Facts{HeartbeatAge: time.Second}, StateReconciling, EventRecovered, false, false},
		{"fresh/recovers cubelet_down", cubeletDown, Facts{HeartbeatAge: time.Second}, StateReconciling, EventRecovered, false, false},
		{"stale/below grace", nil, Facts{HeartbeatAge: 30 * time.Second, AgentEnabled: true}, "", "", false, false},
		{"stale/agent ok", nil, Facts{HeartbeatAge: 3 * time.Minute, AgentEnabled: true, AgentProbeOK: true}, StateCubeletDown, EventCubeletDown, false, false},
		{"stale/agent down", nil, Facts{HeartbeatAge: 3 * time.Minute, AgentEnabled: true}, StateDown, EventDown, false, true},
		{"stale/no agent", nil, Facts{HeartbeatAge: 3 * time.Minute}, StateDown, EventDown, false, true},
		{"no agent below grace", nil, Facts{HeartbeatAge: 30 * time.Second}, "", "", false, false},
		{"already down quiet", down, Facts{HeartbeatAge: 6 * time.Minute}, "", "", false, false},
		{"already down repeats", downDue, Facts{HeartbeatAge: 6 * time.Minute}, StateDown, EventDown, true, false},
		{"cubelet_down repeats", cubeletDown, Facts{HeartbeatAge: 3 * time.Minute, AgentEnabled: true, AgentProbeOK: true}, StateCubeletDown, EventCubeletDown, true, false},
		{"cubelet_down quiet", recentCubeletDown, Facts{HeartbeatAge: 3 * time.Minute, AgentEnabled: true, AgentProbeOK: true}, "", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.prev, tc.facts, now, testThresholds())
			if got.State != tc.wantState || got.Alert != tc.wantAlert || got.Repeat != tc.wantRepeat || got.Isolate != tc.wantIsolat {
				t.Fatalf("Evaluate=%+v want state=%q alert=%q repeat=%v isolate=%v", got, tc.wantState, tc.wantAlert, tc.wantRepeat, tc.wantIsolat)
			}
		})
	}
}

func TestEvaluateAutoIsolateRespectsExistingBlock(t *testing.T) {
	now := time.Now()
	dec := Evaluate(nil, Facts{HeartbeatAge: 3 * time.Minute, SchedulingBlocked: true}, now, testThresholds())
	if dec.State != StateDown || dec.Isolate {
		t.Fatalf("already isolated node must not ask for isolation: %+v", dec)
	}
}

func TestMarshalEventEnvelope(t *testing.T) {
	raw, err := MarshalEvent("n1", "inc-1", EventDown, "critical", map[string]any{"affected": map[string]int{"evacuable_template": 2}})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["version"] != "v2" || body["type"] != EventDown || body["node_id"] != "n1" {
		t.Fatalf("unexpected envelope: %v", body)
	}
	data, _ := body["event_data"].(map[string]any)
	if data["severity"] != "critical" || data["incident_id"] != "inc-1" {
		t.Fatalf("unexpected event_data: %v", data)
	}
}

func TestMarshalEventRequiresNodeID(t *testing.T) {
	if _, err := MarshalEvent("", "", EventMassUnreachable, "critical", nil); err == nil {
		t.Fatal("empty node_id must be rejected")
	}
	raw, err := MarshalEvent(ClusterNodeID, "", EventMassUnreachable, "critical", map[string]any{"total": 10})
	if err != nil {
		t.Fatalf("cluster-scoped event: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["node_id"] != ClusterNodeID {
		t.Fatalf("node_id=%v want %q", body["node_id"], ClusterNodeID)
	}
}
