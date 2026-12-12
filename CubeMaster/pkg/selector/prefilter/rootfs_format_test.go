// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package prefilter

import (
	"context"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func healthyNode(id string, versions string) *node.Node {
	now := time.Now()
	n := &node.Node{
		InsID: id, IP: "10.0.0.1", Healthy: true,
		MetaDataUpdateAt: now, MetricUpdate: now, MetricLocalUpdateAt: now,
	}
	if versions != "" {
		n.Versions = []node.ComponentVersion{{Component: "cubelet-rootfs-formats", Version: versions}}
	}
	return n
}

func TestNodeAdmittedExcludesNodeNotSupportingErofs(t *testing.T) {
	plain := healthyNode("node-plain", "")
	capable := healthyNode("node-erofs", "ext4,erofs")
	selCtx := &selctx.SelectorCtx{Ctx: context.Background(), ReqRes: &selctx.RequestResource{RootfsFormat: "erofs"}}

	if NodeAdmitted(selCtx, plain) {
		t.Fatal("a node that does not report erofs support must not be admitted for an erofs request")
	}
	if !NodeAdmitted(selCtx, capable) {
		t.Fatal("a node reporting erofs support must be admitted for an erofs request")
	}
}

func TestNodeAdmittedExt4RequestUnaffectedByCapability(t *testing.T) {
	plain := healthyNode("node-plain", "")
	selCtx := &selctx.SelectorCtx{Ctx: context.Background(), ReqRes: &selctx.RequestResource{}}
	if !NodeAdmitted(selCtx, plain) {
		t.Fatal("an ext4 (empty format) request must admit a node that reports no rootfs format capability")
	}
}

func TestNodeAdmittedNilReqResTreatedAsExt4(t *testing.T) {
	plain := healthyNode("node-plain", "")
	selCtx := &selctx.SelectorCtx{Ctx: context.Background()} // ReqRes left nil
	if !NodeAdmitted(selCtx, plain) {
		t.Fatal("a nil ReqRes must behave like an ext4 request (RequiredRootfsFormat is nil-safe)")
	}
}

// Select (the plain scheduling path) must apply the same unconditional
// exclusion as the single-node NodeAdmitted gate used by SelectPinned.
func TestSelectExcludesNodesNotSupportingErofs(t *testing.T) {
	plain := healthyNode("node-plain", "")
	capable := healthyNode("node-erofs", "ext4,erofs")

	original := getSchedulableNodesByInstanceType
	getSchedulableNodesByInstanceType = func(n int, product string) node.NodeList {
		return node.NodeList{plain, capable}
	}
	t.Cleanup(func() { getSchedulableNodesByInstanceType = original })

	got, err := NewPreFilter().Select(&selctx.SelectorCtx{
		Ctx: context.Background(), InstanceType: "valid",
		ReqRes: &selctx.RequestResource{RootfsFormat: "erofs"},
	})
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 || got[0].ID() != capable.ID() {
		t.Fatalf("Select kept %+v, want only %s", got, capable.ID())
	}
}
