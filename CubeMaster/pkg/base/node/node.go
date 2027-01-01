// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package node is the basic unit of a host
package node

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
)

// HostFacts is the scheduler-side view of a node's static host identity. It
// duplicates nodemeta.HostFacts to keep base/node free of a nodemeta import.
type HostFacts struct {
	CPUVendor             string `json:"cpu_vendor,omitempty"`
	CPUModel              string `json:"cpu_model,omitempty"`
	CPUIDHash             string `json:"cpuid_hash,omitempty"`
	HostKernelRelease     string `json:"host_kernel_release,omitempty"`
	HostKernelFingerprint string `json:"host_kernel_fingerprint,omitempty"`
	KVMAPIVersion         int    `json:"kvm_api_version,omitempty"`
	KVMModuleFingerprint  string `json:"kvm_module_fingerprint,omitempty"`
	KVMModuleTaint        string `json:"kvm_module_taint,omitempty"`
}

// IsZero reports whether no meaningful host fact was collected.
func (f *HostFacts) IsZero() bool {
	if f == nil {
		return true
	}
	return f.CPUVendor == "" && f.CPUModel == "" && f.CPUIDHash == "" &&
		f.HostKernelRelease == "" && f.HostKernelFingerprint == "" && f.KVMAPIVersion == 0 &&
		f.KVMModuleFingerprint == "" && f.KVMModuleTaint == ""
}

type Node struct {
	Index int    `json:"Index,omitempty"`
	InsID string `json:"InstanceID,omitempty"`
	UUID  string `json:"uuid,omitempty"`
	IP    string `json:"IP,omitempty"`

	CpuTotal int `json:"CpuTotal,omitempty"`

	MemMBTotal int64  `json:"MemMBTotal,omitempty"`
	Zone       string `json:"Zone,omitempty"`
	Region     string `json:"Region,omitempty"`

	SystemDiskSize int64 `json:"SystemDiskSize,omitempty"`

	DataDiskSize    int64  `json:"DataDiskSize,omitempty"`
	CPUType         string `json:"CpuType,omitempty"`
	ClusterLabel    string `json:"ClusterLabel,omitempty"`
	InstanceType    string `json:"InstanceType,omitempty"`
	OssClusterLabel string `json:"OssClusterLabel,omitempty"`

	DeviceClass           string  `json:"DeviceClass,omitempty"`
	DeviceID              int64   `json:"DeviceId,omitempty"`
	MachineHostIP         string  `json:"MachineHostIP,omitempty"`
	InstanceFamily        string  `json:"InstanceFamily,omitempty"`
	DedicatedClusterId    string  `json:"DedicatedClusterId,omitempty"`
	VirtualNodeQuotaArray []int64 `json:"VirtualNodeQuotaArray,omitempty" `

	HostStatus string `json:"HostStatus,omitempty"`

	CreateConcurrentNum int64 `json:"CreateConcurrentNum,omitempty"`

	MaxMvmLimit int64 `json:"MaxMvmLimit,omitempty"`

	QuotaCpu int64 `json:"QuotaCpu,omitempty"`

	QuotaMem int64 `json:"QuotaMem,omitempty"`

	MetaDataUpdateAt time.Time `json:"MetaDataUpdateAt,omitempty"`

	HeartbeatReceivedAt time.Time `json:"HeartbeatReceivedAt,omitempty"`

	// HeartbeatObservedAt is CubeMaster's own clock when HeartbeatReceivedAt last
	// changed, so reachability never compares clocks across control planes.
	HeartbeatObservedAt time.Time `json:"-"`

	ReportedReady bool `json:"ReportedReady,omitempty"`

	Healthy bool `json:"Healthy"`

	UnhealthyReason string `json:"UnhealthyReason,omitempty"`

	// score holds the async multi-factor score as float64 bits; the async
	// scorer writes it while scheduler readers read concurrently (atomic).
	score atomic.Uint64

	QuotaCpuUsage int64 `json:"QuotaCpuUsage,omitempty"`

	QuotaMemUsage int64 `json:"QuotaMemUsage,omitempty"`

	CpuUtil float64 `json:"CpuUtil,omitempty"`

	CpuLoadUsage float64 `json:"CpuLoadUsage,omitempty"`

	MemUsage int64 `json:"MemUsage,omitempty"`

	// HasLoadMetrics marks that CpuUtil / MemUsage carry a fresh
	// physical-load reading from the cubelet's sampler (issue #1939).
	// When false the values are meaningless placeholders and the
	// scheduler's physical-resource filters must fail closed instead of
	// reading them as a zero (idle) load.
	HasLoadMetrics bool `json:"HasLoadMetrics,omitempty"`

	// LoadMetricUpdate is the cubelet-side sampling instant of the load
	// group, and LoadMetricLocalUpdateAt is this replica's clock at the
	// moment a *new* reading (a changed load_update_at) actually arrived.
	// Freshness is judged with the local clock via LoadMetricLocalUpdateAt,
	// never by comparing the cubelet clock against the master clock.
	LoadMetricUpdate        time.Time `json:"LoadMetricUpdate,omitempty"`
	LoadMetricLocalUpdateAt time.Time `json:"LoadMetricLocalUpdateAt,omitempty"`

	// LoadUpdateRaw mirrors the load_update_at value last seen in Redis so
	// the arrival of a new reading can be detected without cross-host clock
	// comparisons. Internal to this process; not persisted or exported.
	LoadUpdateRaw string `json:"-"`

	DataDiskUsagePer    float64 `json:"DataDiskUsagePer,omitempty"`
	StorageDiskUsagePer float64 `json:"StorageDiskUsagePer,omitempty"`
	SysDiskUsagePer     float64 `json:"SysDiskUsagePer,omitempty"`

	MvmNum int64 `json:"mvm_num,omitempty"`

	MetricUpdate time.Time `json:"MetricUpdateAt,omitempty"`

	MetricLocalUpdateAt time.Time `json:"MetricLocalUpdateAt,omitempty"`

	RealTimeCreateNum int64 `json:"RealTimeCreateNum,omitempty"`

	LocalCreateNum int64 `json:"LocalCreateNum,omitempty"`

	NicQueues int64 `json:"nic_queues,omitempty"`

	NodeLabels     map[string]string `json:"NodeLabels,omitempty"`
	LocalTemplates []string          `json:"LocalTemplates,omitempty"`

	// Versions carries the real version of each component installed on the
	// node. Populated by CubeOps /internal/v1/nodes; consumed by templatecenter
	// compat scan via localcache.GetNode.
	Versions []ComponentVersion `json:"Versions,omitempty"`

	// HostFacts carries the host-level identity (CPU feature set, host kernel,
	// KVM ABI) used for cross-node snapshot restore compatibility. A local copy
	// of nodemeta.HostFacts kept here to avoid the nodemeta → base/node import
	// cycle, mirroring how masterclient.HostFacts duplicates the same shape.
	HostFacts *HostFacts `json:"HostFacts,omitempty"`

	// schedulingDisabled is the cordon flag (true → block new sandboxes).
	// Exposed via SchedulingDisabled() / JSON as "SchedulingDisabled".
	schedulingDisabled atomic.Bool

	labelsCache *nodeLabelsCacheStore
}

// DecodeSchedulingDisabled reports whether labels cordon the node.
// Key absent → false; key present (canonical "true" or any other value) → true
// so corrupt/non-canonical values fail closed.
func DecodeSchedulingDisabled(labels map[string]string) bool {
	if labels == nil {
		return false
	}
	_, ok := labels[constants.LabelSchedulingDisabled]
	return ok
}

// SetSchedulingDisabled stores the concurrent-safe cordon flag.
func (n *Node) SetSchedulingDisabled(disabled bool) {
	if n == nil {
		return
	}
	n.schedulingDisabled.Store(disabled)
}

// SchedulingDisabled reports whether this node is cordoned.
func (n *Node) SchedulingDisabled() bool {
	return n != nil && n.schedulingDisabled.Load()
}

// IsMarkedDown reports whether the node carries the down disposition label.
// An absent label is a healthy node.
func (n *Node) IsMarkedDown() bool {
	if n == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(n.NodeLabels[constants.NodeDispositionLabel]), constants.NodeDispositionDown)
}

// SchedulingAllowed reports whether this node may receive new sandboxes based
// solely on cordon state (health / metrics are orthogonal).
func (n *Node) SchedulingAllowed() bool {
	return n != nil && !n.schedulingDisabled.Load()
}

// SetScore stores the async multi-factor score.
func (n *Node) SetScore(score float64) {
	if n == nil {
		return
	}
	n.score.Store(math.Float64bits(score))
}

// GetScore returns the async multi-factor score.
func (n *Node) GetScore() float64 {
	if n == nil {
		return 0
	}
	return math.Float64frombits(n.score.Load())
}

// MarshalJSON emits SchedulingDisabled and Score from their atomic fields.
func (n *Node) MarshalJSON() ([]byte, error) {
	type Alias Node
	return json.Marshal(&struct {
		*Alias
		SchedulingDisabled bool    `json:"SchedulingDisabled"`
		Score              float64 `json:"Score,omitempty"`
	}{
		Alias:              (*Alias)(n),
		SchedulingDisabled: n.SchedulingDisabled(),
		Score:              n.GetScore(),
	})
}

// UnmarshalJSON loads SchedulingDisabled into the atomic cordon flag. Score is
// a pointer so a JSON document without the key keeps the current value instead
// of silently zeroing it; an explicit 0 still clears it.
func (n *Node) UnmarshalJSON(data []byte) error {
	type Alias Node
	aux := &struct {
		*Alias
		SchedulingDisabled bool     `json:"SchedulingDisabled"`
		Score              *float64 `json:"Score,omitempty"`
	}{
		Alias: (*Alias)(n),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	n.SetSchedulingDisabled(aux.SchedulingDisabled)
	if aux.Score != nil {
		n.SetScore(*aux.Score)
	}
	return nil
}

type nodeLabelsCache struct {
	labels map[string]string
}

type nodeLabelsCacheStore struct {
	cache atomic.Pointer[nodeLabelsCache]
}

var nodeLabelsCacheInitMu sync.Mutex

func (n *Node) Clone() *Node {
	if n == nil {
		return nil
	}
	// Clone provides a best-effort read-side snapshot. Mutable counters such
	// such as LocalCreateNum and schedulingDisabled are read
	// atomically. Fields are copied explicitly so the atomic noCopy marker is
	// never copied by value.
	localCreateNum := atomic.LoadInt64(&n.LocalCreateNum)
	schedulingDisabled := n.SchedulingDisabled()
	cloned := &Node{
		Index: n.Index, InsID: n.InsID, UUID: n.UUID, IP: n.IP,
		CpuTotal: n.CpuTotal, MemMBTotal: n.MemMBTotal, Zone: n.Zone, Region: n.Region,
		SystemDiskSize: n.SystemDiskSize, DataDiskSize: n.DataDiskSize,
		CPUType: n.CPUType, ClusterLabel: n.ClusterLabel, InstanceType: n.InstanceType,
		OssClusterLabel: n.OssClusterLabel, DeviceClass: n.DeviceClass, DeviceID: n.DeviceID,
		MachineHostIP: n.MachineHostIP, InstanceFamily: n.InstanceFamily,
		DedicatedClusterId: n.DedicatedClusterId, HostStatus: n.HostStatus,
		CreateConcurrentNum: n.CreateConcurrentNum, MaxMvmLimit: n.MaxMvmLimit,
		QuotaCpu: n.QuotaCpu, QuotaMem: n.QuotaMem, MetaDataUpdateAt: n.MetaDataUpdateAt,
		HeartbeatReceivedAt: n.HeartbeatReceivedAt, HeartbeatObservedAt: n.HeartbeatObservedAt,
		ReportedReady: n.ReportedReady, Healthy: n.Healthy, UnhealthyReason: n.UnhealthyReason,
		QuotaCpuUsage: n.QuotaCpuUsage, QuotaMemUsage: n.QuotaMemUsage,
		CpuUtil: n.CpuUtil, CpuLoadUsage: n.CpuLoadUsage, MemUsage: n.MemUsage,
		DataDiskUsagePer: n.DataDiskUsagePer, StorageDiskUsagePer: n.StorageDiskUsagePer,
		SysDiskUsagePer: n.SysDiskUsagePer, MvmNum: n.MvmNum, MetricUpdate: n.MetricUpdate,
		MetricLocalUpdateAt: n.MetricLocalUpdateAt, RealTimeCreateNum: n.RealTimeCreateNum,
		LocalCreateNum: localCreateNum, NicQueues: n.NicQueues,
	}
	cloned.SetSchedulingDisabled(schedulingDisabled)
	cloned.SetScore(n.GetScore())
	if n.VirtualNodeQuotaArray != nil {
		cloned.VirtualNodeQuotaArray = append([]int64(nil), n.VirtualNodeQuotaArray...)
	}
	if n.NodeLabels != nil {
		cloned.NodeLabels = make(map[string]string, len(n.NodeLabels))
		for k, v := range n.NodeLabels {
			cloned.NodeLabels[k] = v
		}
	}
	if n.LocalTemplates != nil {
		cloned.LocalTemplates = append([]string(nil), n.LocalTemplates...)
	}
	if n.HostFacts != nil {
		hf := *n.HostFacts
		cloned.HostFacts = &hf
	}
	if n.Versions != nil {
		cloned.Versions = append([]ComponentVersion(nil), n.Versions...)
	}
	return cloned
}

func (n *Node) labelsCacheStore() *nodeLabelsCacheStore {
	if n.labelsCache != nil {
		return n.labelsCache
	}
	nodeLabelsCacheInitMu.Lock()
	defer nodeLabelsCacheInitMu.Unlock()
	if n.labelsCache == nil {
		n.labelsCache = &nodeLabelsCacheStore{}
	}
	return n.labelsCache
}

func (n *Node) ID() string {
	if n.InsID == "" {
		return n.IP
	}
	return n.InsID
}

func (n *Node) HostIP() string { return n.IP }

func (n *Node) LocalCreateNumIncrBy(i int64) int64 {
	return atomic.AddInt64(&n.LocalCreateNum, i)
}

func (n *Node) Labels() map[string]string {
	cacheStore := n.labelsCacheStore()
	if cache := cacheStore.cache.Load(); cache != nil {
		return cache.labels
	}

	// Canonical affinity keys derived from Node struct fields always take
	// priority over node-reported labels, so they are written last.
	labels := make(map[string]string, len(n.NodeLabels)+6)
	for k, v := range n.NodeLabels {
		labels[k] = v
	}
	labels[constants.AffinityKeyZone] = n.Zone
	labels[constants.AffinityKeyClusterID] = n.ClusterLabel
	labels[constants.AffinityKeyCPUType] = n.CPUType
	labels[constants.AffinityKeyMemorySize] = fmt.Sprintf("%dMi", n.QuotaMem)
	labels[constants.AffinityKeyCPUCores] = fmt.Sprintf("%dm", n.QuotaCpu)
	labels[constants.AffinityKeyInstanceType] = n.InstanceType
	cache := &nodeLabelsCache{labels: labels}
	if cacheStore.cache.CompareAndSwap(nil, cache) {
		return labels
	}
	if cache := cacheStore.cache.Load(); cache != nil {
		return cache.labels
	}
	return labels
}

func (n *Node) InvalidateLabelsCache() {
	if n.labelsCache != nil {
		n.labelsCache.cache.Store(nil)
	}
}

type NodeList []*Node

func (l *NodeList) Append(value ...*Node) NodeList {
	*l = append(*l, value...)
	return *l
}

func (l NodeList) Len() int {
	return len(l)
}

func (l NodeList) String() string {
	return utils.InterfaceToString(l)
}

func (l NodeList) AllSortByIndex() NodeList {
	sort.Slice(l, func(i, j int) bool {
		return l[i].Index < l[j].Index
	})
	return l
}

func (l NodeList) IndexByPage(index, pageSize int) ([]*Node, int) {
	size := l.Len()
	if size == 0 {
		return nil, -1
	}
	if pageSize <= 0 || index < 0 {
		return nil, -1
	}

	if !l.supportsIndexPagination() {
		start := index
		if start <= 0 {
			start = 1
		}
		if start > size {
			return nil, -1
		}
		startPos := start - 1
		endPos := startPos + pageSize
		if endPos > size {
			endPos = size
		}
		return l[startPos:endPos], endPos
	}

	maxIndex := l[size-1].Index
	if index > maxIndex {
		return nil, -1
	}

	if index == maxIndex {
		return l[size-1:], maxIndex
	}

	startIndex := 0
	for i, v := range l {
		if v.Index >= index {
			startIndex = i
			break
		}
	}

	endIndex := startIndex + pageSize
	if endIndex > size {
		endIndex = size
	}

	return l[startIndex:endIndex], l[endIndex-1].Index
}

func (l NodeList) supportsIndexPagination() bool {
	if len(l) == 0 {
		return false
	}
	prev := 0
	for _, n := range l {
		if n == nil || n.Index <= 0 {
			return false
		}
		if prev > 0 && n.Index < prev {
			return false
		}
		prev = n.Index
	}
	return true
}

type NodeScoreList []*NodeScore

type NodeScore struct {
	InsID string

	OrigNode *Node

	Score float64

	MvmNum int64
}

func (n *NodeScore) ID() string {
	return n.InsID
}

func (l *NodeScoreList) Append(value ...*NodeScore) NodeScoreList {
	*l = append(*l, value...)
	return *l
}

func (l *NodeScoreList) Remove(elems ...*NodeScore) {
	for _, n := range elems {
		for i, v := range *l {
			if v.InsID == n.InsID {
				*l = append((*l)[:i], (*l)[i+1:]...)
			}
		}
	}
}

func (l NodeScoreList) Len() int {
	return len(l)
}

func (l NodeScoreList) String() string {
	return utils.InterfaceToString(l)
}

func (l NodeScoreList) AllSortByScore() NodeScoreList {
	sort.Slice(l, func(i, j int) bool {
		return l[i].Score > l[j].Score
	})
	return l
}

// ComponentVersion carries the real version of one component installed on a
// node. Mirrors CubeOps model.ComponentVersion and Cubelet-side
// masterclient.ComponentVersion. JSON tags match CubeOps SchedulerNode.Versions
// so data flows CubeOps → localcache without translation.
type ComponentVersion struct {
	Component string `json:"component"`
	Version   string `json:"version,omitempty"`
	Commit    string `json:"commit,omitempty"`
	BuildTime string `json:"build_time,omitempty"`
	Source    string `json:"source,omitempty"`
	Variant   string `json:"variant,omitempty"`
}
