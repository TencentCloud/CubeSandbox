// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package restoreplace

import (
	"context"
	"errors"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func TestWithRootfsFormatClonesRatherThanMutates(t *testing.T) {
	original := &selctx.RequestResource{TemplateID: "tpl-1"}
	got := withRootfsFormat(original, "erofs")
	if got == original {
		t.Fatal("withRootfsFormat must return a copy, not the caller's pointer")
	}
	if got.RootfsFormat != "erofs" {
		t.Fatalf("RootfsFormat = %q, want erofs", got.RootfsFormat)
	}
	if got.TemplateID != "tpl-1" {
		t.Fatalf("TemplateID = %q, want preserved tpl-1", got.TemplateID)
	}
	if original.RootfsFormat != "" {
		t.Fatal("the caller's original ReqRes must be left untouched")
	}
}

func TestWithRootfsFormatEmptyKeepsOriginalPointer(t *testing.T) {
	original := &selctx.RequestResource{TemplateID: "tpl-1"}
	if got := withRootfsFormat(original, ""); got != original {
		t.Fatal("an empty format must return reqRes unchanged (same pointer)")
	}
	if got := withRootfsFormat(original, "   "); got != original {
		t.Fatal("a whitespace-only format must also be treated as empty")
	}
}

func TestWithRootfsFormatNilReqRes(t *testing.T) {
	got := withRootfsFormat(nil, "erofs")
	if got == nil || got.RootfsFormat != "erofs" {
		t.Fatalf("withRootfsFormat(nil, erofs) = %+v, want a fresh ReqRes with RootfsFormat=erofs", got)
	}
}

// TestDecideOriginPathCarriesRootfsFormat proves Input.RootfsFormat reaches
// the origin-path selector (via cloneReqResForOrigin/newSelector) all the
// way to selectPinnedFn, which is what the real scheduler.SelectPinned uses
// to gate node admission (see prefilter.NodeAdmitted / backofffilter).
func TestDecideOriginPathCarriesRootfsFormat(t *testing.T) {
	resetPlacementSeams(t)
	origin := &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true}
	lookupNodeFn = func(nodeID, nodeIP string) *node.Node { return origin }

	var gotFormat string
	selectPinnedFn = func(sel *selctx.SelectorCtx, pinned node.NodeList) (*node.Node, error) {
		if sel.ReqRes != nil {
			gotFormat = sel.ReqRes.RootfsFormat
		}
		return origin, nil
	}
	listCompatibleFn = func(ctx context.Context, origin *nodemeta.HostFacts) ([]compatibleCandidate, error) {
		t.Fatal("must not list compatible nodes when origin can schedule")
		return nil, nil
	}

	got, err := Decide(context.Background(), Input{
		SnapshotID:          "snap-1",
		Backend:             constants.SnapshotBackendCubestor,
		RemoteStatus:        constants.RemoteStatusReady,
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: originFactsJSON(),
		RootfsFormat:        "erofs",
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got.CrossNode || got.NodeID != "node-a" {
		t.Fatalf("want origin node-a, got %+v", got)
	}
	if gotFormat != "erofs" {
		t.Fatalf("origin-path selector saw RootfsFormat=%q, want erofs", gotFormat)
	}
}

// TestDecideCrossNodePathCarriesRootfsFormat is the cross-node twin: when
// origin cannot schedule, the cross-node selector must still see the
// required rootfs format.
func TestDecideCrossNodePathCarriesRootfsFormat(t *testing.T) {
	resetPlacementSeams(t)
	origin := &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: false}
	peer := &node.Node{InsID: "node-b", IP: "10.0.0.2", Healthy: true}
	lookupNodeFn = func(nodeID, nodeIP string) *node.Node { return origin }
	listCompatibleFn = func(ctx context.Context, origin *nodemeta.HostFacts) ([]compatibleCandidate, error) {
		return []compatibleCandidate{{NodeID: "node-b", NodeIP: "10.0.0.2"}}, nil
	}
	var gotFormat string
	selectNodeFn = func(ctx context.Context, instanceType string, reqRes *selctx.RequestResource, scope []string) (*node.Node, error) {
		if reqRes != nil {
			gotFormat = reqRes.RootfsFormat
		}
		return peer, nil
	}

	got, err := Decide(context.Background(), Input{
		SnapshotID:          "snap-1",
		Backend:             constants.SnapshotBackendCubestor,
		RemoteStatus:        constants.RemoteStatusReady,
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: originFactsJSON(),
		InstanceType:        "cubebox",
		RootfsFormat:        "erofs",
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if !got.CrossNode || got.NodeID != "node-b" {
		t.Fatalf("want cross-node node-b, got %+v", got)
	}
	if gotFormat != "erofs" {
		t.Fatalf("cross-node selector saw RootfsFormat=%q, want erofs", gotFormat)
	}
}

// An Input with no RootfsFormat must leave the RootfsFormat field unset on
// the ReqRes the selector sees (ext4 behavior unchanged from before formats
// existed). The selector still receives a clone, not the caller's own
// pointer: cloneReqResForOrigin always copies and overrides fields such as
// TemplateID regardless of format, so this test asserts field values, not
// pointer identity, and the caller's own explicit value is confirmed
// untouched by inspecting it after Decide returns.
func TestDecideWithoutRootfsFormatLeavesRootfsFormatFieldUnset(t *testing.T) {
	resetPlacementSeams(t)
	origin := &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true}
	lookupNodeFn = func(nodeID, nodeIP string) *node.Node { return origin }
	var sawReqRes *selctx.RequestResource
	selectPinnedFn = func(sel *selctx.SelectorCtx, pinned node.NodeList) (*node.Node, error) {
		sawReqRes = sel.ReqRes
		return origin, nil
	}

	explicit := &selctx.RequestResource{TemplateID: "tpl-pinned"}
	_, err := Decide(context.Background(), Input{
		SnapshotID:          "snap-1",
		Backend:             constants.SnapshotBackendCubestor,
		RemoteStatus:        constants.RemoteStatusReady,
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: originFactsJSON(),
		ReqRes:              explicit,
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if sawReqRes == nil || sawReqRes.RootfsFormat != "" {
		t.Fatalf("expected empty RootfsFormat when Input.RootfsFormat is unset, got %+v", sawReqRes)
	}
	if explicit.TemplateID != "tpl-pinned" || explicit.RootfsFormat != "" {
		t.Fatalf("Decide must not mutate the caller's own ReqRes, got %+v", explicit)
	}
}

// TestDecideRootfsFormatUnknownOriginSchedulablePlacesAtOrigin proves a
// resume whose artifact format could not be read still places at the origin
// when the origin can take it: the format only matters for a cross-node
// move, which never happens in this branch.
func TestDecideRootfsFormatUnknownOriginSchedulablePlacesAtOrigin(t *testing.T) {
	resetPlacementSeams(t)
	origin := &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true}
	lookupNodeFn = func(nodeID, nodeIP string) *node.Node { return origin }
	selectPinnedFn = func(sel *selctx.SelectorCtx, pinned node.NodeList) (*node.Node, error) {
		return origin, nil
	}
	listCompatibleFn = func(ctx context.Context, origin *nodemeta.HostFacts) ([]compatibleCandidate, error) {
		t.Fatal("must not list compatible nodes when origin can schedule")
		return nil, nil
	}
	selectNodeFn = func(ctx context.Context, instanceType string, reqRes *selctx.RequestResource, scope []string) (*node.Node, error) {
		t.Fatal("must not run the cross-node selector when origin can schedule")
		return nil, nil
	}

	got, err := Decide(context.Background(), Input{
		SnapshotID:          "snap-unknown-origin-ok",
		Backend:             constants.SnapshotBackendCubestor,
		RemoteStatus:        constants.RemoteStatusReady,
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: originFactsJSON(),
		RootfsFormatUnknown: true,
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got.CrossNode || got.NodeID != "node-a" {
		t.Fatalf("want origin node-a, got %+v", got)
	}
}

// TestDecideRootfsFormatUnknownOriginNotSchedulableFailsClosed proves a
// resume is held, never moved cross-node, when the format could not be
// determined and the origin itself cannot take the job right now.
func TestDecideRootfsFormatUnknownOriginNotSchedulableFailsClosed(t *testing.T) {
	resetPlacementSeams(t)
	origin := isolatedOrigin("node-a", "10.0.0.1")
	lookupNodeFn = func(nodeID, nodeIP string) *node.Node { return origin }
	listCompatibleFn = func(ctx context.Context, origin *nodemeta.HostFacts) ([]compatibleCandidate, error) {
		t.Fatal("must not list compatible nodes when the rootfs format is unknown")
		return nil, nil
	}
	selectNodeFn = func(ctx context.Context, instanceType string, reqRes *selctx.RequestResource, scope []string) (*node.Node, error) {
		t.Fatal("must not run the cross-node selector when the rootfs format is unknown")
		return nil, nil
	}

	_, err := Decide(context.Background(), Input{
		SnapshotID:          "snap-unknown-origin-down",
		Backend:             constants.SnapshotBackendCubestor,
		RemoteStatus:        constants.RemoteStatusReady,
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: originFactsJSON(),
		RootfsFormatUnknown: true,
	})
	if !errors.Is(err, ErrRootfsFormatUnknown) {
		t.Fatalf("Decide error = %v, want ErrRootfsFormatUnknown", err)
	}
}
