// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

// rootfsFormatFilter keeps the nodes whose Cubelet reports the request's
// rootfs format. Only EROFS narrows the set: every Cubelet runs ext4, and a
// request without a format is ext4.
//
// The prefilter and the backoff filter apply the same check unconditionally,
// so a scheduler configuration that does not list this filter still never
// places an EROFS sandbox on a node that cannot run it. Listing it makes the
// rejection visible as its own stage.
type rootfsFormatFilter struct{}

// NewRootfsFormatFilter returns the rootfs_format filter.
func NewRootfsFormatFilter() *rootfsFormatFilter { return &rootfsFormatFilter{} }

func (*rootfsFormatFilter) ID() string { return constants.SelectorFilterID + "/rootfs_format" }

func (f *rootfsFormatFilter) String() string { return f.ID() }

func (f *rootfsFormatFilter) Select(selCtx *selctx.SelectorCtx) (node.NodeList, error) {
	inList := selCtx.Nodes()
	format := selCtx.ReqRes.RequiredRootfsFormat()
	if format == "" {
		return inList, nil
	}
	nodes := make(node.NodeList, 0, inList.Len())
	for i := range inList {
		if !nodemeta.NodeSupportsRootfsFormat(inList[i], format) {
			log.G(selCtx.Ctx).Warnf("%v select:%v cannot run %s rootfs (no %s=%s reported)",
				f.ID(), inList[i].ID(), format, nodemeta.ComponentCubeletRootfsFormats, format)
			continue
		}
		nodes.Append(inList[i])
	}
	return nodes, nil
}
