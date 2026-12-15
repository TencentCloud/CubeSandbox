// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package selctx provides context with selected node
package selctx

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/smallnest/weighted"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/affinity"
	"golang.org/x/exp/rand"
	"k8s.io/apimachinery/pkg/api/resource"
)

type SelectorCtx struct {
	Ctx                context.Context
	ReqRes             *RequestResource
	RequestLabels      map[string]string
	SnapshotVersion    string
	lastBadFilters     []*node.Node
	result             node.NodeList
	snapshot           node.NodeList
	snapshotFacts      map[string]SnapshotNodeFacts
	snapshotFactsOwned bool

	// profileName is stamped by Select and may be read concurrently by the
	// create path after a timeout, so it goes through atomic accessors.
	profileName atomic.Value // string
	// rejectReason is stamped by filters whose all-reject explains a later
	// no_node failure (e.g. the realtime create concurrency guard); filters
	// run concurrently, so it goes through atomic accessors.
	rejectReason    atomic.Value // string
	selName         string
	rSelect         weighted.W
	resultWithScore node.NodeScoreList

	Affinity     Affinity
	InstanceType string

	// rejectLogShown is the per-request budget for per-node reject lines,
	// shared by every filter in the pipeline. Filters run concurrently over
	// the same candidate set, so a per-filter budget multiplied log volume by
	// the filter count without adding diagnostic value.
	rejectLogShown atomic.Int32
}

// rejectLogBudget is how many per-node reject lines one request prints in
// total across all filters before the rest collapse into a counted summary.
const rejectLogBudget = 3

// TakeRejectLogSlot reserves one per-request reject-log budget slot. It
// returns false once the budget is exhausted; callers then count the rejection
// instead of logging it. The counter is shared across concurrently running
// filters, so the budget is honoured for the request as a whole.
func (s *SelectorCtx) TakeRejectLogSlot() bool {
	if s == nil {
		return false
	}
	return s.rejectLogShown.Add(1) <= rejectLogBudget
}

// SetProfileName records the profile that routed this request.
func (s *SelectorCtx) SetProfileName(name string) { s.profileName.Store(name) }

// GetProfileName returns the stamped profile name, or "" if Select has not
// stamped one yet.
func (s *SelectorCtx) GetProfileName() string {
	if value := s.profileName.Load(); value != nil {
		return value.(string)
	}
	return ""
}

// RejectReasonConcurrencyLimit marks a no-candidate outcome caused by the
// realtime_create_num guard rejecting every candidate (cluster-wide create
// concurrency saturated). The value is used verbatim as the reason label of
// scheduler_attempts_total.
const RejectReasonConcurrencyLimit = "concurrency_limit"

// SetRejectReason stamps the reason that explains a subsequent no-candidate
// failure; "" clears it. Select clears the stamp at entry so retries of a
// reused SelectorCtx never leak a stale reason into a new attempt.
func (s *SelectorCtx) SetRejectReason(reason string) { s.rejectReason.Store(reason) }

// GetRejectReason returns the stamped reject reason, or "" if none.
func (s *SelectorCtx) GetRejectReason() string {
	if value := s.rejectReason.Load(); value != nil {
		if reason, ok := value.(string); ok {
			return reason
		}
	}
	return ""
}

type Affinity struct {
	NodeSelector        affinity.NodeSelector
	BackoffNodeSelector affinity.NodeSelector
	NodePrefererd       affinity.PreferredSchedulingTerms
}

type RequestResource struct {
	Cpu            resource.Quantity
	Mem            resource.Quantity
	SystemDiskSize int64
	EnableSlowPath bool

	ErofsImages []*ImageSpec

	TemplateID             string
	TemplateNodeScope      []string
	EnforceSnapshotStorage bool
	// AllowNonLocalTemplate skips the "template／snapshot must already be
	// local on the node" check. Used for shared-remote-ready cross-node
	// restore, where Cubelet opens the shared package on demand.
	AllowNonLocalTemplate bool
	// RootfsFormat is the rootfs format the sandbox runs on ("erofs"), or
	// empty for ext4. A node must report the format to be a candidate.
	RootfsFormat string
}

// RequiredRootfsFormat returns the rootfs format a node must support for the
// request, or "" when every node qualifies.
func (r *RequestResource) RequiredRootfsFormat() string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.RootfsFormat)
}

type ImageSpec struct {
	ImageID string
}

type SnapshotNodeFacts struct {
	TemplateLocal          bool
	TemplateLocalKnown     bool
	SnapshotStorageAllowed bool
	SnapshotStorageKnown   bool
}

var snapshotSequence atomic.Uint64

// FreezeSnapshot defensively clones all mutable request and node data used by
// plugins and assigns a version shared by the whole scheduling pipeline — a
// second ownership boundary on top of the clones the local cache already
// returns, protecting test/benchmark callers that inject their own nodes.
func (s *SelectorCtx) FreezeSnapshot() {
	s.freeze(true)
}

// FreezeMetadata is FreezeSnapshot without the per-node deep clone: it shares
// the node objects with result and is only safe when no consumer reads
// SnapshotNodes (today only gRPC external plugins do).
func (s *SelectorCtx) FreezeMetadata() {
	s.freeze(false)
}

func (s *SelectorCtx) freeze(cloneNodes bool) {
	if s == nil {
		return
	}
	if s.Ctx == nil {
		s.Ctx = context.Background()
	}
	if s.result != nil {
		if cloneNodes {
			frozen := make(node.NodeList, 0, len(s.result))
			for _, candidate := range s.result {
				frozen = append(frozen, candidate.Clone())
			}
			s.result = frozen
		}
		s.snapshot = append(node.NodeList(nil), s.result...)
	}
	if s.ReqRes != nil {
		request := *s.ReqRes
		request.TemplateNodeScope = append([]string(nil), s.ReqRes.TemplateNodeScope...)
		if s.ReqRes.ErofsImages != nil {
			request.ErofsImages = make([]*ImageSpec, 0, len(s.ReqRes.ErofsImages))
			for _, image := range s.ReqRes.ErofsImages {
				if image == nil {
					request.ErofsImages = append(request.ErofsImages, nil)
					continue
				}
				cloned := *image
				request.ErofsImages = append(request.ErofsImages, &cloned)
			}
		}
		s.ReqRes = &request
	}
	if s.RequestLabels != nil {
		labels := make(map[string]string, len(s.RequestLabels))
		for key, value := range s.RequestLabels {
			labels[key] = value
		}
		s.RequestLabels = labels
	}
	// AdoptSnapshotFacts already handed us a map nobody else mutates. Copying
	// it again was a full extra allocation on every create.
	if s.snapshotFacts != nil && !s.snapshotFactsOwned {
		facts := make(map[string]SnapshotNodeFacts, len(s.snapshotFacts))
		for nodeID, value := range s.snapshotFacts {
			facts[nodeID] = value
		}
		s.snapshotFacts = facts
	}
	s.snapshotFactsOwned = true
	s.SnapshotVersion = fmt.Sprintf("%d-%d", time.Now().UnixNano(), snapshotSequence.Add(1))
}

func New(name string) *SelectorCtx {
	s := &SelectorCtx{
		selName: name,
	}
	switch name {
	case "random":
		s.rSelect = &randomSelect{
			r: rand.New(rand.NewSource(uint64(time.Now().UnixNano()))),
		}
	case "sw":
		s.rSelect = &weighted.SW{}
	case "rw":
		s.rSelect = weighted.NewRandW()
	case "rrw":
		s.rSelect = &weighted.RRW{}
	default:
		s.rSelect = &randomSelect{
			r: rand.New(rand.NewSource(uint64(time.Now().UnixNano()))),
		}
	}
	return s
}

func (s *SelectorCtx) Nodes() node.NodeList {
	return s.result
}

// SnapshotNodes returns the complete frozen node set for SnapshotVersion. It
// remains stable while result is narrowed by Filter plugins.
func (s *SelectorCtx) SnapshotNodes() node.NodeList {
	return s.snapshot
}

func (s *SelectorCtx) SetSnapshotFacts(facts map[string]SnapshotNodeFacts) {
	s.snapshotFacts = facts
	s.snapshotFactsOwned = false
}

// AdoptSnapshotFacts stores facts that the caller will not mutate. freeze then
// skips the defensive copy.
func (s *SelectorCtx) AdoptSnapshotFacts(facts map[string]SnapshotNodeFacts) {
	s.snapshotFacts = facts
	s.snapshotFactsOwned = true
}

func (s *SelectorCtx) SnapshotFacts(nodeID string) (SnapshotNodeFacts, bool) {
	if s == nil || s.snapshotFacts == nil {
		return SnapshotNodeFacts{}, false
	}
	facts, ok := s.snapshotFacts[nodeID]
	return facts, ok
}

func (s *SelectorCtx) LeastNodes(n int) node.NodeList {
	size := s.result.Len()
	if n >= 0 && n <= size {
		return s.result[0:n]
	}
	return s.result
}

func (s *SelectorCtx) SetNodes(list node.NodeList) {
	s.result = list
	s.resultWithScore = nil
}

func (s *SelectorCtx) LeastScoreNodes(n int) node.NodeScoreList {
	size := s.resultWithScore.Len()
	if n >= 0 && n <= size {
		return s.resultWithScore[0:n]
	}
	return s.resultWithScore
}

func (s *SelectorCtx) SetNodeScoreList(list node.NodeScoreList) {
	s.resultWithScore = list

	if list.Len() == 0 {
		return
	}
	s.result = s.result[:0]

	for i := range list {
		s.result = append(s.result, list[i].OrigNode)
	}
}

func (s *SelectorCtx) GetResCpuFromCtx() *resource.Quantity {
	if s.ReqRes == nil {
		return nil
	}
	return &s.ReqRes.Cpu
}

func (s *SelectorCtx) GetResMemFromCtx() *resource.Quantity {
	if s.ReqRes == nil {
		return nil
	}
	return &s.ReqRes.Mem
}

func (s *SelectorCtx) GetReqRes() *RequestResource {
	return s.ReqRes
}

func (s *SelectorCtx) LeastRandomSelect(n int) *node.Node {
	// Clear items accumulated by a previous selection attempt before reusing
	// this selector context.
	s.rSelect.RemoveAll()
	added := 0
	if s.resultWithScore.Len() == 0 {

		leastNodes := s.LeastNodes(n)
		for i := range leastNodes {
			s.rSelect.Add(leastNodes[i], 1)
		}
		added = leastNodes.Len()
	} else if s.resultWithScore.Len() > 0 {
		leastNodes := s.LeastScoreNodes(n)
		for i := range leastNodes {
			s.rSelect.Add(leastNodes[i].OrigNode, int(leastNodes[i].Score*1e6))
		}
		added = leastNodes.Len()
	} else {
		return nil
	}
	if added == 0 {
		// No candidates to draw from; Next would panic on an empty selector.
		return nil
	}

	item := s.rSelect.Next()
	rn, ok := item.(*node.Node)
	if !ok {
		return nil
	}
	return rn
}

func (s *SelectorCtx) AddLastBadNode(n *node.Node) {
	s.lastBadFilters = append(s.lastBadFilters, n)
}

func (s *SelectorCtx) FilterOut(n *node.Node) bool {
	if s.lastBadFilters == nil {
		return false
	}
	if n == nil {
		return true
	}
	for i := range s.lastBadFilters {
		if s.lastBadFilters[i].ID() == n.ID() {
			return true
		}
	}
	return false
}
