// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func runtimeOfferedTestCtx(runtimeHandler string) *selctx.SelectorCtx {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.ReqRes = &selctx.RequestResource{RuntimeHandler: runtimeHandler}
	ctx.SetNodes(node.NodeList{
		&node.Node{InsID: "tinyvm-node", IP: "10.0.0.1", NodeLabels: map[string]string{
			constants.NodeLabelRuntime: constants.RuntimeHandlerTinyVM,
		}},
		&node.Node{InsID: "plain-node", IP: "10.0.0.2"},
		&node.Node{InsID: "runc-node", IP: "10.0.0.3", NodeLabels: map[string]string{
			constants.NodeLabelRuntime: constants.RuntimeHandlerRunc,
		}},
	})
	return ctx
}

func TestRuntimeOfferedFilterKeepsOnlyNodesOfferingTheRuntime(t *testing.T) {
	got, err := NewRuntimeOfferedFilter().Select(runtimeOfferedTestCtx(constants.RuntimeHandlerTinyVM))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != "tinyvm-node" {
		t.Fatalf("expected only the labelled node, got %v", got)
	}
}

func TestRuntimeOfferedFilterPassesRequestsForTheDefaultRuntime(t *testing.T) {
	got, err := NewRuntimeOfferedFilter().Select(runtimeOfferedTestCtx(""))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("an unnamed runtime must not filter nodes, got %d", len(got))
	}
}

func TestRuntimeOfferedFilterRejectsWhenNoNodeOffersTheRuntime(t *testing.T) {
	got, err := NewRuntimeOfferedFilter().Select(runtimeOfferedTestCtx("does-not-exist"))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no candidates, got %v", got)
	}
}
