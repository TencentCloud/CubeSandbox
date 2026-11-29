// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

// runtimeOfferedFilter keeps a create request that names a runtime handler on
// the nodes that advertise that runtime.
//
// A template's runtime handler travels on the create request (and from there
// into RequestResource). An empty handler means the default cube runtime,
// which every node is expected to offer, so such requests pass untouched.
// Otherwise the node must carry NodeLabelRuntime=<handler>; the label is set
// by the node itself (Cubelet reports it as a node label), so a cluster that
// mixes runtimes places each sandbox only on a node that can run it.
type runtimeOfferedFilter struct{}

func NewRuntimeOfferedFilter() *runtimeOfferedFilter {
	return &runtimeOfferedFilter{}
}

func (f *runtimeOfferedFilter) ID() string {
	return constants.SelectorFilterID + "/runtime_offered"
}

func (f *runtimeOfferedFilter) String() string {
	return f.ID()
}

func (f *runtimeOfferedFilter) Select(selCtx *selctx.SelectorCtx) (node.NodeList, error) {
	inList := selCtx.Nodes()
	reqRes := selCtx.GetReqRes()
	if reqRes == nil {
		return inList, nil
	}
	runtimeHandler := strings.TrimSpace(reqRes.RuntimeHandler)
	if runtimeHandler == "" {
		return inList, nil
	}

	nodes := make(node.NodeList, 0, inList.Len())
	rejects := newRejectLog(selCtx)
	for i := range inList {
		offered := ""
		if inList[i] != nil {
			offered = strings.TrimSpace(inList[i].Labels()[constants.NodeLabelRuntime])
		}
		if offered != runtimeHandler {
			rejects.warnf("%v select:%v runtime=%s is not offered (label %s=%q)",
				f.ID(), inList[i].ID(), runtimeHandler, constants.NodeLabelRuntime, offered)
			continue
		}
		nodes.Append(inList[i])
	}
	rejects.flush(f.ID())
	return nodes, nil
}
