// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

// templateLocalityFilter keeps template-bound requests on nodes that have
// cached the template image and are within the allowed scheduling scope.
type templateLocalityFilter struct{}

func NewTemplateLocalityFilter() *templateLocalityFilter {
	return &templateLocalityFilter{}
}

func (l *templateLocalityFilter) ID() string {
	return constants.SelectorFilterID + "/" + "template_locality"
}

func (l *templateLocalityFilter) String() string {
	return l.ID()
}

// Select checks the scheduling scope and, when required, local replica availability.
func (l *templateLocalityFilter) Select(selCtx *selctx.SelectorCtx) (node.NodeList, error) {
	inList := selCtx.Nodes()
	reqRes := selCtx.GetReqRes()
	if reqRes == nil {
		return inList, nil
	}
	requireLocal := reqRes.TemplateID != "" && !reqRes.AllowNonLocalTemplate
	if !requireLocal && len(reqRes.TemplateNodeScope) == 0 {
		return inList, nil
	}

	// Cross-node restores can include an ID and IP for every compatible
	// host. Index them once instead of scanning the scope for each node.
	// Only a nil index is unrestricted: an all-blank scope matches nothing.
	var scope sets.Set[string]
	if len(reqRes.TemplateNodeScope) > 0 {
		scope = make(sets.Set[string], len(reqRes.TemplateNodeScope))
		for _, item := range reqRes.TemplateNodeScope {
			if key := strings.TrimSpace(item); key != "" {
				scope.Insert(key)
			}
		}
	}

	nodes := make(node.NodeList, 0, inList.Len())
	rejects := newRejectLog(selCtx)
	for _, n := range inList {
		if scope != nil && n != nil && !scope.HasAny(n.ID(), n.HostIP()) {
			rejects.warnf("%v select:%v template=%s not in template scope", l.ID(), n.ID(), reqRes.TemplateID)
			continue
		}
		if requireLocal {
			facts, frozen := selCtx.SnapshotFacts(n.ID())
			templateLocal := false
			if frozen && facts.TemplateLocalKnown {
				templateLocal = facts.TemplateLocal
			} else {
				templateLocal = localcache.GetImageStateByNode(reqRes.TemplateID, n.ID()) != nil
			}
			if !templateLocal {
				rejects.warnf("%v select:%v template=%s not local", l.ID(), n.ID(), reqRes.TemplateID)
				continue
			}
			if reqRes.EnforceSnapshotStorage {
				storageAllowed := false
				if frozen && facts.SnapshotStorageKnown {
					storageAllowed = facts.SnapshotStorageAllowed
				} else {
					storageAllowed = snapshotStorageNodeAllowed(n)
				}
				if !storageAllowed {
					rejects.warnf("%v select:%v template=%s snapshot storage unavailable", l.ID(), n.ID(), reqRes.TemplateID)
					continue
				}
			}
		}
		nodes.Append(n)
	}
	rejects.flush(l.ID())
	if log.IsDebug() {
		log.G(selCtx.Ctx).Debugf("%v select:%v", l.ID(), nodes.String())
	}
	return nodes, nil
}

func snapshotStorageNodeAllowed(n *node.Node) bool {
	if n == nil {
		return false
	}
	state, ok := localcache.GetSnapshotStorageState(n.ID(), n.HostIP())
	if !ok {
		return false
	}
	return localcache.IsSnapshotStorageWriteAllowed(state.Mode)
}
