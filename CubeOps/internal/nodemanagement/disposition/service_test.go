// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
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

type fakeNodeView struct {
	labels map[string]map[string]string
	ops    []string
}

func (f *fakeNodeView) ListNodes(context.Context) ([]*model.NodeSnapshot, error) { return nil, nil }
func (f *fakeNodeView) UpdateNodeLabels(_ context.Context, nodeID string, labels map[string]string, _ string) error {
	if f.labels == nil {
		f.labels = map[string]map[string]string{}
	}
	if f.labels[nodeID] == nil {
		f.labels[nodeID] = map[string]string{}
	}
	for k, v := range labels {
		f.labels[nodeID][k] = v
	}
	return nil
}
func (f *fakeNodeView) DeleteNodeLabel(_ context.Context, nodeID, key, _ string) error {
	delete(f.labels[nodeID], key)
	return nil
}
func (f *fakeNodeView) SetNodeSchedulingDisabled(context.Context, string, bool, string, string) (*model.NodeSnapshot, error) {
	return nil, nil
}
func (f *fakeNodeView) RecordOperation(_ context.Context, _ string, opType, _, _ string) error {
	f.ops = append(f.ops, opType)
	return nil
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

	got, err := svc.MarkDown(context.Background(), "node-a", "alice")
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
