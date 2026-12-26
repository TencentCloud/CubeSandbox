// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"errors"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

// memFilter rejects nodes whose free quota memory or physical free memory
// cannot fit the request.
type memFilter struct {
}

func NewMemFilter() *memFilter {
	return &memFilter{}
}

func (l *memFilter) ID() string {
	return constants.SelectorFilterID + "/" + "mem"
}

func (l *memFilter) String() string {
	return l.ID()
}

func (l *memFilter) Select(selCtx *selctx.SelectorCtx) (node.NodeList, error) {
	memq := selCtx.GetResMemFromCtx()
	sconf := config.GetConfig().Scheduler
	if memq == nil || sconf == nil {
		return nil, errors.New("memFilter: memq or sconf is nil")
	}
	inList := selCtx.Nodes()
	nodes := make(node.NodeList, 0, inList.Len())
	rejects := newRejectLog(selCtx)
	// Round up like Cubelet admission: floor would admit a node one MiB short.
	memReqMB := (memq.Value() + (1 << 20) - 1) / (1 << 20)
	for i := range inList {
		quotaMemFree := inList[i].QuotaMem -
			sconf.EffectiveAllocated(inList[i].QuotaMemUsage)

		if quotaMemFree < memReqMB {
			rejects.warnf("%v select:%v, quotaMemFree:%v, memq:%v",
				l.ID(), inList[i].ID(), quotaMemFree, memReqMB)
			continue
		}

		// Physical-load guard (issue #1939). MemUsage is only meaningful when
		// the cubelet delivered a fresh load reading; without one the values
		// are placeholders that would read as an idle host, so fail closed
		// unless the operator explicitly opted out.
		if !loadMetricsFresh(inList[i], sconf) {
			if !sconf.AllowMissingLoadMetrics {
				rejects.warnf("%v select:%v, no fresh host load metrics (mem guard skipped is unsafe)",
					l.ID(), inList[i].ID())
				continue
			}
			nodes.Append(inList[i])
			continue
		}

		loadMemFree := inList[i].MemMBTotal - inList[i].MemUsage
		nodeMaxMemReservedInMB := sconf.GetEffectiveNodeMaxMemReservedInMB(inList[i].InstanceType, inList[i].QuotaMem)

		if loadMemFree < memReqMB+nodeMaxMemReservedInMB {
			rejects.warnf("%v select:%v, loadMemFree:%v, expectWithReserved:%v",
				l.ID(), inList[i].ID(), loadMemFree, memReqMB+nodeMaxMemReservedInMB)
			continue
		}
		nodes.Append(inList[i])
	}
	rejects.flush(l.ID())
	if log.IsDebug() {
		log.G(selCtx.Ctx).Debugf("%v select:%v", l.ID(), nodes.String())
	}
	return nodes, nil
}

// loadMetricsFresh reports whether the node carries a physical-load reading
// that is recent enough to trust. Presence gates on the HasLoadMetrics flag;
// age is judged with the *local* arrival clock (LoadMetricLocalUpdateAt),
// which is stamped when a new reading actually reaches this replica — never
// by comparing the cubelet's clock against the master's clock (issue #2870
// review: clock skew would either reject forever or never go stale). A
// non-positive LoadMetricUpdateTimeout disables the age check and trusts
// presence alone; this also keeps direct-constructed test configs (which do
// not run the defaults pre-handler) from rejecting everything.
func loadMetricsFresh(n *node.Node, sconf *config.WrapperSchedulerConf) bool {
	if sconf == nil || !n.HasLoadMetrics {
		return false
	}
	if sconf.LoadMetricUpdateTimeout <= 0 {
		return true
	}
	if n.LoadMetricLocalUpdateAt.IsZero() {
		return false
	}
	return time.Since(n.LoadMetricLocalUpdateAt) <= sconf.LoadMetricUpdateTimeout
}
