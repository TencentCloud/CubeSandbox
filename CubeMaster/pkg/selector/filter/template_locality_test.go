// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	fwk "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/framework"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func TestTemplateLocalityFilterSelect(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(localcache.GetImageStateByNode, func(templateID string, nodeID string) *fwk.ImageStateSummary {
		if templateID == "tpl-1" && nodeID == "node-a" {
			return fwk.NewImageStateSummary(1, "", nodeID)
		}
		return nil
	})

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{TemplateID: "tpl-1"}
	ctx.SetNodes(node.NodeList{
		&node.Node{InsID: "node-a", IP: "10.0.0.1"},
		&node.Node{InsID: "node-b", IP: "10.0.0.2"},
	})

	got, err := NewTemplateLocalityFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 node after locality filter, got %d", len(got))
	}
	if got[0].ID() != "node-a" {
		t.Fatalf("expected node-a to remain after locality filter, got %s", got[0].ID())
	}
}

func TestTemplateLocalityFilterHonorsTemplateNodeScopeWithoutTemplateID(t *testing.T) {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{
		TemplateNodeScope: []string{"node-b"},
	}
	ctx.SetNodes(node.NodeList{
		&node.Node{InsID: "node-a", IP: "10.0.0.1"},
		&node.Node{InsID: "node-b", IP: "10.0.0.2"},
	})

	got, err := NewTemplateLocalityFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != "node-b" {
		t.Fatalf("expected only node-b from scope, got %v", got)
	}
}

func TestTemplateLocalityFilterScopeMatching(t *testing.T) {
	nodes := node.NodeList{
		{InsID: "node-a", IP: "10.0.0.1"},
		{InsID: "node-b", IP: "10.0.0.2"},
		{InsID: "node-c"},
	}
	for _, tc := range []struct {
		name  string
		scope []string
		want  node.NodeList
	}{
		{"unrestricted", nil, nodes},
		{"blank entries deny all", []string{"", " \t "}, nil},
		{"mixed keys keep candidate order", []string{" node-b ", "", "10.0.0.1\t", "node-b"}, nodes[:2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := selctx.New("random")
			ctx.Ctx = context.Background()
			ctx.ReqRes = &selctx.RequestResource{
				TemplateID:            "tpl",
				AllowNonLocalTemplate: true,
				TemplateNodeScope:     tc.scope,
			}
			ctx.SetNodes(nodes)
			got, err := NewTemplateLocalityFilter().Select(ctx)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("Select: got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestTemplateLocalityFilterAllowNonLocalSkipsImageState(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(localcache.GetImageStateByNode, func(templateID string, nodeID string) *fwk.ImageStateSummary {
		t.Fatal("AllowNonLocalTemplate must not require a local replica")
		return nil
	})

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{
		TemplateID:             "snap-1",
		TemplateNodeScope:      []string{"node-b"},
		AllowNonLocalTemplate:  true,
		EnforceSnapshotStorage: true,
	}
	ctx.SetNodes(node.NodeList{
		&node.Node{InsID: "node-a", IP: "10.0.0.1"},
		&node.Node{InsID: "node-b", IP: "10.0.0.2"},
	})

	got, err := NewTemplateLocalityFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != "node-b" {
		t.Fatalf("expected only node-b, got %v", got)
	}
}

func TestTemplateLocalityFilterIgnoresNonTemplateRequests(t *testing.T) {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{}
	ctx.SetNodes(node.NodeList{
		&node.Node{InsID: "node-a", IP: "10.0.0.1"},
		&node.Node{InsID: "node-b", IP: "10.0.0.2"},
	})

	got, err := NewTemplateLocalityFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected filter to keep all nodes for non-template requests, got %d", len(got))
	}
}

func TestTemplateLocalityFilterHonorsTemplateNodeScopeAndStorageState(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(localcache.GetImageStateByNode, func(templateID string, nodeID string) *fwk.ImageStateSummary {
		if templateID == "snap-1" && (nodeID == "node-a" || nodeID == "node-b") {
			return fwk.NewImageStateSummary(1, "", nodeID)
		}
		return nil
	})
	localcache.SetSnapshotStorageState(localcache.SnapshotStorageState{
		NodeID: "node-a",
		NodeIP: "10.0.0.1",
		Mode:   "warn",
	})
	localcache.SetSnapshotStorageState(localcache.SnapshotStorageState{
		NodeID: "node-b",
		NodeIP: "10.0.0.2",
		Mode:   "reject",
	})

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{
		TemplateID:             "snap-1",
		TemplateNodeScope:      []string{"node-a", "node-b"},
		EnforceSnapshotStorage: true,
	}
	ctx.SetNodes(node.NodeList{
		&node.Node{InsID: "node-a", IP: "10.0.0.1"},
		&node.Node{InsID: "node-b", IP: "10.0.0.2"},
		&node.Node{InsID: "node-c", IP: "10.0.0.3"},
	})

	got, err := NewTemplateLocalityFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != "node-a" {
		t.Fatalf("expected only node-a to remain, got %v", got)
	}
}

func TestTemplateLocalityFilterUsesFrozenSnapshotFacts(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetImageStateByNode, func(string, string) *fwk.ImageStateSummary {
		t.Fatal("filter must not reread image state after the snapshot is frozen")
		return nil
	})
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{TemplateID: "tpl-1"}
	ctx.SetNodes(node.NodeList{&node.Node{InsID: "node-a"}})
	ctx.SetSnapshotFacts(map[string]selctx.SnapshotNodeFacts{
		"node-a": {TemplateLocal: true, TemplateLocalKnown: true},
	})
	ctx.FreezeSnapshot()
	got, err := NewTemplateLocalityFilter().Select(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID() != "node-a" {
		t.Fatalf("frozen snapshot result = %v", got)
	}
}
