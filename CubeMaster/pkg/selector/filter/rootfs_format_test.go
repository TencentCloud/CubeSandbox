// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func nodeReportingRootfsFormats(id, versions string) *node.Node {
	n := &node.Node{InsID: id}
	if versions != "" {
		n.Versions = []node.ComponentVersion{{Component: nodemeta.ComponentCubeletRootfsFormats, Version: versions}}
	}
	return n
}

func TestRootfsFormatFilterPassesEverythingForExt4Request(t *testing.T) {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{} // empty RootfsFormat = ext4
	nodes := node.NodeList{
		nodeReportingRootfsFormats("no-report", ""),
		nodeReportingRootfsFormats("ext4-only", "ext4"),
		nodeReportingRootfsFormats("erofs-capable", "ext4,erofs"),
	}
	ctx.SetNodes(nodes)

	got, err := NewRootfsFormatFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ext4 request must admit every node, got %v", got.String())
	}
}

func TestRootfsFormatFilterExcludesUnsupportedNodesForErofs(t *testing.T) {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{RootfsFormat: "erofs"}
	nodes := node.NodeList{
		nodeReportingRootfsFormats("no-report", ""),
		nodeReportingRootfsFormats("ext4-only", "ext4"),
		nodeReportingRootfsFormats("erofs-capable", "ext4,erofs"),
		nodeReportingRootfsFormats("erofs-case-space", " EROFS , ext4 "),
	}
	ctx.SetNodes(nodes)

	got, err := NewRootfsFormatFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("erofs request must keep only the two capable nodes, got %v", got.String())
	}
	kept := map[string]bool{}
	for _, n := range got {
		kept[n.ID()] = true
	}
	if !kept["erofs-capable"] || !kept["erofs-case-space"] {
		t.Fatalf("expected erofs-capable and erofs-case-space to be kept, got %v", got.String())
	}
}

func TestRootfsFormatFilterID(t *testing.T) {
	f := NewRootfsFormatFilter()
	if f.ID() == "" {
		t.Fatal("filter ID must not be empty")
	}
	if f.String() != f.ID() {
		t.Fatalf("String() = %q, want ID() = %q", f.String(), f.ID())
	}
}
