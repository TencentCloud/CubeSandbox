// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package webhook

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func validNodeEventSnapshot(t *testing.T) EventSnapshot {
	t.Helper()
	id := uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	body, err := json.Marshal(map[string]any{
		"id":         id.String(),
		"version":    VersionV2,
		"type":       TypeNodeHealthDown,
		"timestamp":  now.Format(time.RFC3339Nano),
		"node_id":    "10.0.0.2",
		"event_data": map[string]any{"severity": "critical", "affected": map[string]int{"evacuable_template": 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return EventSnapshot{ID: id, Type: TypeNodeHealthDown, OccurredAt: now, Body: body}
}

func TestRestoreNodeEventAcceptsValidEnvelope(t *testing.T) {
	snap := validNodeEventSnapshot(t)
	ev, err := RestoreNodeEvent(snap)
	if err != nil {
		t.Fatalf("RestoreNodeEvent: %v", err)
	}
	if ev.ID() != snap.ID || ev.Type() != TypeNodeHealthDown || !ev.OccurredAt().Equal(snap.OccurredAt) {
		t.Fatalf("restored event mismatch: %+v", ev)
	}
}

func TestRestoreNodeEventRejectsInvalidEnvelopes(t *testing.T) {
	mutate := func(s EventSnapshot, f func(map[string]any)) EventSnapshot {
		var body map[string]any
		_ = json.Unmarshal(s.Body, &body)
		f(body)
		raw, _ := json.Marshal(body)
		s.Body = raw
		return s
	}
	cases := []struct {
		name string
		snap EventSnapshot
	}{
		{"nil id", func() EventSnapshot { s := validNodeEventSnapshot(t); s.ID = uuid.Nil; return s }()},
		{"lifecycle type", func() EventSnapshot { s := validNodeEventSnapshot(t); s.Type = TypeCreated; return s }()},
		{"zero time", func() EventSnapshot { s := validNodeEventSnapshot(t); s.OccurredAt = time.Time{}; return s }()},
		{"empty body", func() EventSnapshot { s := validNodeEventSnapshot(t); s.Body = nil; return s }()},
		{"bad json", func() EventSnapshot { s := validNodeEventSnapshot(t); s.Body = []byte("{"); return s }()},
		{"id mismatch", mutate(validNodeEventSnapshot(t), func(m map[string]any) { m["id"] = uuid.NewString() })},
		{"wrong version", mutate(validNodeEventSnapshot(t), func(m map[string]any) { m["version"] = "v1" })},
		{"type mismatch", mutate(validNodeEventSnapshot(t), func(m map[string]any) { m["type"] = TypeNodeHealthRecovered })},
		{"empty node", mutate(validNodeEventSnapshot(t), func(m map[string]any) { m["node_id"] = " " })},
		{"bad timestamp", mutate(validNodeEventSnapshot(t), func(m map[string]any) { m["timestamp"] = "yesterday" })},
		{"bad event_data", mutate(validNodeEventSnapshot(t), func(m map[string]any) { m["event_data"] = "x" })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RestoreNodeEvent(tc.snap); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestOriginAllowsNodeEventsSeparately(t *testing.T) {
	if !OriginNodeOps.Allows(TypeNodeHealthDown) {
		t.Fatal("node ops origin must publish node events")
	}
	if OriginNodeOps.Allows(TypeCreated) || OriginLifecycle.Allows(TypeNodeHealthDown) {
		t.Fatal("origins must not cross lifecycle and node events")
	}
}
