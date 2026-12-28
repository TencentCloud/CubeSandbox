// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/nodehealth"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"gorm.io/gorm"
)

type local struct {
	cache           *cache.Cache
	locality        *templateLocality
	event           chan *Event
	db              *gorm.DB
	dbAddr          string
	lockMetaData    sync.Mutex
	lockSortedNodes sync.RWMutex

	sortedNodesByClusters map[string]node.NodeList
	totalSelfNodes        int64

	// emptySyncStreak counts consecutive empty CubeOps responses before eviction.
	emptySyncStreak atomic.Int32

	// synced is set once any node-view sync succeeded (an empty view is valid).
	synced atomic.Bool
	// syncedAt is the last successful sync in UnixNano; stored before synced.
	syncedAt atomic.Int64
	// resumedAt is the first successful sync after a gap over viewStaleAfter.
	resumedAt atomic.Int64
	// stallWarnedAt rate-limits the mass heartbeat-stall warning (UnixNano).
	stallWarnedAt atomic.Int64
	absence       absenceTracker
}

// The node and template-locality stores exist from package load so nodemeta
// query APIs (GetNodeHostFacts / GetPersistedNodeHostFacts) are fail-closed
// before localcache.Init, matching the pre-migration global.nodes empty map.
var l = &local{
	cache:                 cache.New(0, 0),
	locality:              newTemplateLocality(),
	sortedNodesByClusters: make(map[string]node.NodeList),
}

// OnGuestAgentVersionChanged is registered by template compatibility
// management. It is called when a node's guest-image or cube-agent version
// changes during a metadata sync. Kept in localcache to avoid a package
// import cycle: localcache never imports templatecenter.
var OnGuestAgentVersionChanged func(nodeID string)

// OnNodeRemoved is registered by templatecenter to drop per-node snapshot
// storage state and template caches. Called outside localcache locks.
var OnNodeRemoved func(nodeID, nodeIP string)

// OnNodeSchedulable is registered by templatecenter to wake the template
// replica backfill. It is called when a node enters the view healthy and
// schedulable, or becomes so on a metadata sync. Called outside localcache
// locks, on the sync goroutine: it must not block.
var OnNodeSchedulable func(nodeID string)

// notifyNodeSchedulable reports a not-schedulable to schedulable transition.
func notifyNodeSchedulable(nodeID string, before, after bool) {
	if !before && after && OnNodeSchedulable != nil {
		OnNodeSchedulable(nodeID)
	}
}

// compatVersionsChanged reports whether guest-image or cube-agent versions
// changed between two heartbeats. Only these two components participate in
// template compatibility; kernel/shim are stored but do not trigger a rescan.
func compatVersionsChanged(prev, next []node.ComponentVersion) bool {
	prevMap := versionsToMap(prev)
	nextMap := versionsToMap(next)
	for _, component := range []string{"guest-image", "cube-agent"} {
		if prevMap[component] != nextMap[component] {
			return true
		}
	}
	return false
}

func versionsToMap(versions []node.ComponentVersion) map[string]string {
	out := make(map[string]string, len(versions))
	for _, v := range versions {
		out[v.Component] = v.Version
	}
	return out
}

func (l *local) loopSelfNodes(ctx context.Context) {
	loadNum := func() int64 {

		realNum := config.GetConfig().Common.DefaultHeadlessServiceNodesNum
		if config.GetConfig().Common.HeadlessServiceName != "" {
			ips, err := net.LookupHost(config.GetConfig().Common.HeadlessServiceName)
			if err != nil {
				CubeLog.WithContext(context.Background()).Fatalf("LookupHost:%v fail:%v",
					config.GetConfig().Common.HeadlessServiceName, err)
			} else {
				realNum = int64(len(ips))
			}
		}

		if realNum <= 0 {
			realNum = config.GetConfig().Common.DefaultHeadlessServiceNodesNum
		}
		return realNum
	}
	l.totalSelfNodes = loadNum()
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recov.WithRecover(func() {
					atomic.StoreInt64(&l.totalSelfNodes, loadNum())
				}, func(panicError interface{}) {
					CubeLog.WithContext(context.Background()).Fatalf("loopSelfNodes panic:%v", panicError)
				})
			}
		}
	}()
}

func (l *local) loop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	checkDeadline := time.Now().Add(config.GetConfig().Common.SyncMetaDataInterval)
	for {
		select {
		case <-ticker.C:
			recov.WithRecover(func() {
				if checkDeadline.After(time.Now()) {

					return
				}
				defer func() {
					checkDeadline = time.Now().Add(config.GetConfig().Common.SyncMetaDataInterval)
				}()

				if err := l.syncAllFromDB(ctx, true); err != nil {
					CubeLog.WithContext(ctx).Errorf("loop_all:%s", err)
				}
				if log.IsDebug() {
					nodes := GetNodes(-1)
					CubeLog.WithContext(context.Background()).Debugf("loop_all,size:%d,nodes:%s",
						nodes.Len(), nodes.String())
				}
			}, func(panicError interface{}) {
				checkDeadline = time.Now().Add(config.GetConfig().Common.SyncMetaDataInterval)
				CubeLog.WithContext(context.Background()).Fatalf("loop panic:%v", panicError)
			})
		case <-ctx.Done():
			return
		}
	}
}

func (l *local) dealEvent(ctx context.Context) {
	for {
		select {
		case e := <-l.event:
			recov.WithRecover(func() {
				if e == nil {
					return
				}
				if externalNodeLoader != nil {
					// CubeOps mode: node data is authoritative from cubeops_loader
					// (full sync every SyncMetaDataInterval). Ignore local DB
					// events to avoid dual-source conflict.
					CubeLog.WithContext(ctx).Debugf("dealEvent: ignored in CubeOps mode: type=%v ids=%v", e.Type, e.InsIDs)
					return
				}
				if DEL == e.Type {
					for _, nodeID := range e.InsIDs {
						l.delNodeCache(ctx, &node.Node{
							InsID: nodeID,
						})
						CubeLog.WithContext(context.Background()).Warnf("Host delete:%v", nodeID)
					}
				} else if ADD == e.Type || UPDATE == e.Type {
					if nodes, err := l.loadFromDBByIDs(e.InsIDs); err == nil {
						for _, node := range nodes {
							if err := l.updateNodeFromMetaData(node); err != nil {

								l.addNodeCache(node)
							}
						}
					} else {
						CubeLog.WithContext(context.Background()).Errorf("loadFromDBByIDs fail:%v", err)
					}
				} else if DOWN == e.Type {
					if nodes, err := l.loadFromDBByIDs(e.InsIDs); err == nil {
						for _, n := range nodes {
							l.downNodeCache(n)
							CubeLog.WithContext(context.Background()).Warnf("Host down:%v", n.ID())
						}
					} else {
						CubeLog.WithContext(context.Background()).Errorf("loadFromDBByIDs fail:%v", err)
					}
				}
			}, func(panicError interface{}) {
				CubeLog.WithContext(context.Background()).Fatalf("dealEvent panic:%v,%v", panicError, e)
			})
		case <-ctx.Done():
			return
		}
	}
}

// checkDirty removes cached nodes absent from allFromDb. quiet skips the
// per-node "is dirty" ERROR for expected bulk evictions.
func (l *local) checkDirty(ctx context.Context, allFromDb map[string]struct{}, quiet bool) {
	elems := l.cache.Items()
	for _, v := range elems {
		h, ok := v.Object.(*node.Node)
		if ok {
			if _, ok := allFromDb[h.InsID]; !ok {
				if !quiet {
					CubeLog.WithContext(context.Background()).Infof("node %s removed from cluster view", h.InsID)
				}
				l.delNodeCache(ctx, h)
			}
		}
	}
}

func (l *local) addNodeCache(n *node.Node) {
	if n == nil {
		CubeLog.WithContext(context.Background()).Warnf("node is nil")
		return
	}
	// A node first seen here starts aging from CubeMaster's own clock.
	if n.HeartbeatObservedAt.IsZero() {
		n.HeartbeatObservedAt = time.Now()
	}
	schedulable := n.Healthy && n.SchedulingAllowed()
	// Same lock as AbsentSince, so no concurrent reader sees "not present"
	// mid-transition and records a bogus absence start for a present node.
	l.absence.withLock(func() {
		l.cache.SetDefault(n.ID(), n)
		l.absence.clearLocked(n.ID())
	})
	l.appendSortedNodes(n)
	notifyNodeSchedulable(n.ID(), false, schedulable)
}

func (l *local) delNodeCache(ctx context.Context, n *node.Node) {
	if n == nil {
		CubeLog.WithContext(context.Background()).Warnf("node is nil")
		return
	}
	l.evictNode(ctx, n.ID(), n.HostIP(), false)
}

// evictNode is the single exit for a node leaving the local view. permanent
// nodes (explicitly deleted via CubeOps) also drop their absence record and
// per-node caches; transient removals keep aging in the absence tracker.
func (l *local) evictNode(ctx context.Context, nodeID, nodeIP string, permanent bool) {
	if nodeID == "" && nodeIP == "" {
		return
	}
	if nodeIP == "" {
		if v, ok := l.cache.Get(nodeID); ok {
			if n, ok := v.(*node.Node); ok && n != nil {
				nodeIP = n.HostIP()
			}
		}
	}
	// Drop both heartbeat-reported and template-center assertions for this node.
	// An empty heartbeat must not be reused here: it would leave registrations
	// that the template center still considers local.
	if nodeID != "" {
		l.locality.removeNode(nodeID)
	}
	// Same atomicity requirement as addNodeCache: see the comment there.
	l.absence.withLock(func() {
		l.cache.Delete(nodeID)
		if permanent {
			l.absence.clearLocked(nodeID)
		} else {
			l.absence.noteAbsentLocked(nodeID, time.Now())
		}
	})
	l.delSortedNodesByID(nodeID)
	DeleteSnapshotStorageState(nodeID, nodeIP)
	if nodeIP != "" {
		if _, inUse := GetNodesByIp(nodeIP); !inUse {
			grpcconn.CloseWorkerConn(cubelet.GetCubeletAddr(nodeIP))
		}
	}
	if OnNodeRemoved != nil {
		OnNodeRemoved(nodeID, nodeIP)
	}
}

func (l *local) delSortedNodesByID(nodeID string) {
	if nodeID == "" {
		return
	}
	l.lockSortedNodes.Lock()
	defer l.lockSortedNodes.Unlock()
	for product, ref := range l.sortedNodesByClusters {
		l.sortedNodesByClusters[product] = filterOutByID(ref, nodeID)
	}
}

func (l *local) downNodeCache(n *node.Node) {
	if n == nil {
		CubeLog.WithContext(context.Background()).Warnf("node is nil")
		return
	}

	if v, exist := l.cache.Get(n.ID()); exist {
		l.lockMetaData.Lock()
		old := v.(*node.Node)
		old.ReportedReady = false
		old.Healthy = false
		old.UnhealthyReason = nodehealth.ReasonReportedNotReady
		old.MetaDataUpdateAt = time.Now()
		l.lockMetaData.Unlock()
		l.delSortedNodes(n)
	}

	grpcconn.CloseWorkerConn(cubelet.GetCubeletAddr(n.HostIP()))
}

func (l *local) getInstanceTypeName(n *node.Node) string {
	product := config.GetInstanceTypeOfClusterLabel(n.OssClusterLabel)
	if product == "" {
		product = constants.DefaultInstanceTypeName
	}
	if _, exists := l.sortedNodesByClusters[product]; !exists {
		product = constants.DefaultInstanceTypeName
	}
	return product
}

// Sorted buckets are traversed by readers after they release the lock, so
// writers build a new slice and swap the map entry instead of editing in place.
// Cost: every add/update copies the bucket, i.e. O(n^2) allocation per full
// sync round (500 nodes ≈ 2 MB, 2000 nodes ≈ 33 MB at the default 1s
// SyncMetaDataInterval). Re-evaluate before scaling the cluster much further.
func (l *local) appendSortedNodes(n *node.Node) {
	if n == nil || !n.Healthy {
		return
	}

	l.lockSortedNodes.Lock()
	defer l.lockSortedNodes.Unlock()
	product := l.getInstanceTypeName(n)
	ref := l.sortedNodesByClusters[product]
	updated := make(node.NodeList, 0, len(ref)+1)
	updated = append(updated, ref...)
	updated = append(updated, n)
	updated.AllSortByIndex()
	l.sortedNodesByClusters[product] = updated
}

// filterOutByID returns a copy of ref without the node carrying id, so callers
// never mutate a slice a reader may still hold after the lock is released.
func filterOutByID(ref node.NodeList, id string) node.NodeList {
	updated := make(node.NodeList, 0, len(ref))
	for _, item := range ref {
		if item.ID() != id {
			updated = append(updated, item)
		}
	}
	return updated
}

func (l *local) delSortedNodes(n *node.Node) {
	l.lockSortedNodes.Lock()
	defer l.lockSortedNodes.Unlock()

	product := l.getInstanceTypeName(n)
	l.sortedNodesByClusters[product] = filterOutByID(l.sortedNodesByClusters[product], n.ID())
}

// updateSortedNodes replaces the bucket entry for n, or appends it when absent.
// n must be the *node.Node currently held by the cache: the bucket is expected
// to hold pointers to cached objects, and a copy would leave the old pointer
// orphaned in the bucket.
func (l *local) updateSortedNodes(n *node.Node) {
	l.lockSortedNodes.Lock()
	defer l.lockSortedNodes.Unlock()
	product := l.getInstanceTypeName(n)
	ref := l.sortedNodesByClusters[product]

	if !n.Healthy {
		l.sortedNodesByClusters[product] = filterOutByID(ref, n.ID())
		return
	}

	updated := make(node.NodeList, 0, len(ref))
	exists := false
	for _, item := range ref {
		if item.ID() == n.ID() {
			updated = append(updated, n)
			exists = true
		} else {
			updated = append(updated, item)
		}
	}
	if !exists {
		updated = append(updated, n)
	}
	updated.AllSortByIndex()
	l.sortedNodesByClusters[product] = updated
}

func (l *local) updateNodeFromMetaData(n *node.Node) error {
	if n == nil {
		return errors.New("node is nil")
	}

	if v, exist := l.cache.Get(n.ID()); exist {

		l.lockMetaData.Lock()
		old := v.(*node.Node)
		prevIP := old.IP
		prevSchedulable := old.Healthy && old.SchedulingAllowed()
		old.IP = n.IP
		old.UUID = n.UUID
		old.CpuTotal = n.CpuTotal
		old.MemMBTotal = n.MemMBTotal
		old.SystemDiskSize = n.SystemDiskSize
		old.DataDiskSize = n.DataDiskSize
		old.Zone = n.Zone
		old.Region = n.Region
		old.QuotaCpu = n.QuotaCpu
		old.QuotaMem = n.QuotaMem
		old.ReportedReady = n.ReportedReady
		old.Healthy = n.Healthy
		old.UnhealthyReason = n.UnhealthyReason
		old.HostStatus = n.HostStatus
		old.CreateConcurrentNum = n.CreateConcurrentNum
		old.MaxMvmLimit = n.MaxMvmLimit
		old.MetaDataUpdateAt = n.MetaDataUpdateAt
		// Compare whole seconds: CubeOps serves nanoseconds from Redis but seconds
		// after a DB rebuild, which must not count as a new heartbeat.
		if old.HeartbeatObservedAt.IsZero() || old.HeartbeatReceivedAt.Unix() != n.HeartbeatReceivedAt.Unix() {
			old.HeartbeatObservedAt = time.Now()
		}
		old.HeartbeatReceivedAt = n.HeartbeatReceivedAt
		old.DeviceClass = n.DeviceClass
		old.DeviceID = n.DeviceID
		old.MachineHostIP = n.MachineHostIP
		old.InstanceFamily = n.InstanceFamily
		old.VirtualNodeQuotaArray = n.VirtualNodeQuotaArray
		old.ClusterLabel = n.ClusterLabel
		old.CPUType = n.CPUType
		old.InstanceType = n.InstanceType
		old.OssClusterLabel = n.OssClusterLabel
		// Host facts must be refreshed on every metadata sync: KVM module state
		// is re-read on each heartbeat (kvm.ko reload / out-of-tree sibling), and
		// a node that first reported facts after being cached would otherwise
		// render them as "-" forever in cubemastercli node list.
		old.HostFacts = n.HostFacts
		var labels map[string]string
		if n.NodeLabels != nil {
			labels = make(map[string]string, len(n.NodeLabels))
			for k, v := range n.NodeLabels {
				labels[k] = v
			}
		}
		old.NodeLabels = labels
		old.InvalidateLabelsCache()
		old.SetSchedulingDisabled(n.SchedulingDisabled())
		prevVersions := old.Versions
		old.Versions = n.Versions
		l.lockMetaData.Unlock()

		if prevIP != "" && prevIP != n.IP {
			if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil {
				if _, inUse := GetNodesByIp(prevIP); !inUse {
					grpcconn.CloseWorkerConn(cubelet.GetCubeletAddr(prevIP))
				}
			}
		}

		l.updateSortedNodes(old)
		notifyNodeSchedulable(n.ID(), prevSchedulable, n.Healthy && n.SchedulingAllowed())

		// Notify template compatibility management when guest-image or
		// cube-agent versions change. Runs outside the metadata lock so the
		// callback can schedule a compat scan without deadlocking.
		if OnGuestAgentVersionChanged != nil && compatVersionsChanged(prevVersions, n.Versions) {
			go OnGuestAgentVersionChanged(n.ID())
		}
		return nil
	} else {
		return fmt.Errorf("item [%s:%s] doesn't exist", n.ID(), n.IP)
	}
}

func (l *local) updateNodeMetric(n *node.Node) error {
	if n == nil {
		return errors.New("node is nil")
	}
	if v, exist := l.cache.Get(n.ID()); exist {

		l.lockMetaData.Lock()
		defer l.lockMetaData.Unlock()
		old := v.(*node.Node)
		old.MetricUpdate = n.MetricUpdate
		old.QuotaCpuUsage = n.QuotaCpuUsage
		old.QuotaMemUsage = n.QuotaMemUsage
		old.CpuLoadUsage = n.CpuLoadUsage
		old.CpuUtil = n.CpuUtil
		old.MemUsage = n.MemUsage
		old.DataDiskUsagePer = n.DataDiskUsagePer
		old.StorageDiskUsagePer = n.StorageDiskUsagePer
		old.SysDiskUsagePer = n.SysDiskUsagePer
		old.MvmNum = n.MvmNum
		old.RealTimeCreateNum = n.RealTimeCreateNum
		old.NicQueues = n.NicQueues
		old.MetricLocalUpdateAt = time.Now().Local()
		return nil
	} else {
		return fmt.Errorf("item %s doesn't exist", n.ID())
	}
}

// IsNodeViewReady reports whether a node view has loaded; an empty synced view
// is ready.
func IsNodeViewReady() bool {
	return l.synced.Load() || l.cache.ItemCount() > 0
}

// IsCachedNodeRoutable reports whether a cached target is present, healthy and
// not marked down. An unloaded node view is fail-open.
func IsCachedNodeRoutable(hostID, hostIP string) bool {
	if !IsNodeViewReady() {
		return true
	}
	hostID = strings.TrimSpace(hostID)
	if hostID != "" {
		n, ok := GetNode(hostID)
		if !ok || n == nil {
			return false
		}
		return n.Healthy && !n.IsMarkedDown()
	}
	n, ok := GetNodesByIp(strings.TrimSpace(hostIP))
	if !ok || n == nil {
		return false
	}
	return n.Healthy && !n.IsMarkedDown()
}
