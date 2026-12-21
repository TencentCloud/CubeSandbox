// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package localcache provides local cache
package localcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/patrickmn/go-cache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db"
	fwk "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/framework"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

type EventType string

const (
	ADD    EventType = "add"
	DEL    EventType = "del"
	UPDATE EventType = "update"
	DOWN   EventType = "down"
)

type Event struct {
	Type   EventType
	InsIDs []string
}

var externalNodeLoader func(context.Context) ([]*node.Node, error)

func RegisterNodeLoader(loader func(context.Context) ([]*node.Node, error)) {
	externalNodeLoader = loader
}

func Init(ctx context.Context) error {
	start := time.Now()
	l.event = make(chan *Event, 1000)
	l.cache = cache.New(0, 0)
	l.locality = newTemplateLocality()
	l.db = db.Init(config.GetDbConfig())
	l.dbAddr = config.GetDbConfig().Addr
	l.totalSelfNodes = config.GetConfig().Common.DefaultHeadlessServiceNodesNum
	l.sortedNodesByClusters = make(map[string]node.NodeList)
	l.sortedNodesByClusters[constants.DefaultInstanceTypeName] = node.NodeList{}
	for _, k := range config.GetSchedulerInstanceTypeConfs() {
		l.sortedNodesByClusters[k] = node.NodeList{}
	}

	if err := l.loadAllFromDB(context.Background()); err != nil {
		return fmt.Errorf("loadAllFromDB:%v", err)
	}

	if err := l.loadMetricFromRedis(); err != nil {
		CubeLog.WithContext(context.Background()).Errorf("loadMetricFromRedis:%v", err)
	}

	l.loopSelfNodes(ctx)

	go l.loop(ctx)
	go l.dealEvent(ctx)

	go l.loopUpdateMetric(ctx)
	CubeLog.WithContext(context.Background()).Debugf("init_all,cost:%v,:%v", time.Since(start), GetNodes(-1).String())

	go l.cleanSandboxCache(ctx)
	go l.runSandboxRouteEventsPublisher(ctx)
	go l.runSandboxRouteEventsConsumer(ctx)
	return nil
}

func GetCacheItems() map[string]cache.Item {
	return l.cache.Items()
}

func GetNodes(n int) node.NodeList {
	nodes := node.NodeList{}
	elems := l.cache.Items()
	now := time.Now()
	for _, v := range elems {
		h, ok := v.Object.(*node.Node)
		if ok {
			nodes.Append(cloneNodeWithCurrentHealth(h, now))
		}
		if n > 0 && nodes.Len() >= n {
			break
		}
	}
	return nodes
}

func GetHealthyNodes(n int) node.NodeList {
	return collectCacheNodes(n, false)
}

func GetHealthyNodesByInstanceType(n int, product string) node.NodeList {
	return collectClusterNodes(n, product, false)
}

// GetSchedulableNodesByInstanceType returns healthy nodes that may receive new
// sandboxes. Cordon filtering happens before limit n so isolated nodes do not
// consume PreSelectNum. Healthy-but-isolated nodes remain in GetHealthyNodes*.
func GetSchedulableNodesByInstanceType(n int, product string) node.NodeList {
	return collectClusterNodes(n, product, true)
}

func collectClusterNodes(n int, product string, requireSchedulable bool) node.NodeList {
	l.lockSortedNodes.RLock()
	clusterNodes, exists := l.sortedNodesByClusters[product]
	l.lockSortedNodes.RUnlock()
	if !exists {
		return collectCacheNodes(n, requireSchedulable)
	}

	nodes := node.NodeList{}
	now := time.Now()
	for _, v := range clusterNodes {
		if n >= 0 && nodes.Len() >= n {
			break
		}
		if requireSchedulable && !v.SchedulingAllowed() {
			continue
		}
		current := cloneNodeWithCurrentHealth(v, now)
		if current.Healthy {
			nodes.Append(current)
		}
	}
	return nodes
}

func collectCacheNodes(n int, requireSchedulable bool) node.NodeList {
	nodes := node.NodeList{}
	elems := l.cache.Items()
	now := time.Now()
	for _, v := range elems {
		if n >= 0 && nodes.Len() >= n {
			break
		}
		h, ok := v.Object.(*node.Node)
		if !ok {
			continue
		}
		if requireSchedulable && !h.SchedulingAllowed() {
			continue
		}
		current := cloneNodeWithCurrentHealth(h, now)
		if current.Healthy {
			nodes.Append(current)
		}
	}
	return nodes
}

func GetNode(id string) (*node.Node, bool) {
	elem, exist := l.cache.Get(id)
	if !exist {
		return nil, exist
	}
	h, ok := elem.(*node.Node)
	if ok {
		return cloneNodeWithCurrentHealth(h, time.Now()), true
	}
	return nil, false
}

// cloneNodeWithCurrentHealth returns a defensive copy of n; CubeMaster trusts
// the CubeOps Healthy verdict without overriding it on sync staleness.
func cloneNodeWithCurrentHealth(n *node.Node, _ time.Time) *node.Node {
	if n == nil {
		return nil
	}
	return n.Clone()
}

// NodeIDs returns every node id in the view as cache keys (node.ID()), which
// is what GetNode accepts; health and absence state are ignored.
func NodeIDs() []string {
	elems := l.cache.Items()
	ids := make([]string, 0, len(elems))
	for k, v := range elems {
		if _, ok := v.Object.(*node.Node); ok {
			ids = append(ids, k)
		}
	}
	return ids
}

func GetNodesByIp(ip string) (*node.Node, bool) {
	elems := l.cache.Items()
	now := time.Now()
	for _, v := range elems {
		h, ok := v.Object.(*node.Node)
		if ok && h.IP == ip {
			return cloneNodeWithCurrentHealth(h, now), true
		}
	}
	return nil, false
}

// IsNodeMarkedDown reports whether the node is marked down in the node cache.
// If nodeID is given but not cached, fallback to nodeIP lookup.
func IsNodeMarkedDown(nodeID, nodeIP string) bool {
	nodeID = strings.TrimSpace(nodeID)
	nodeIP = strings.TrimSpace(nodeIP)
	if nodeID != "" {
		if n, ok := GetNode(nodeID); ok && n != nil {
			return n.IsMarkedDown()
		}
	}
	if nodeIP != "" {
		if n, ok := GetNodesByIp(nodeIP); ok && n != nil {
			return n.IsMarkedDown()
		}
	}
	return false
}

// ResolveNodeIP returns the node's current IP from localcache when nodeID is
// known, falling back to fallbackIP for legacy entries or unknown nodes.
func ResolveNodeIP(nodeID, fallbackIP string) string {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return fallbackIP
	}
	if n, ok := GetNode(nodeID); ok && n.IP != "" {
		return n.IP
	}
	return fallbackIP
}

func UpsertNode(n *node.Node) {
	if n == nil {
		return
	}
	if err := l.updateNodeFromMetaData(n); err != nil {
		l.addNodeCache(n)
	}
}

func NotifyEvent(e *Event) error {
	select {
	case l.event <- e:
		return nil
	default:
		return errors.New("event full")
	}
}

func GetSandboxProxyMap(ctx context.Context, sandboxID string) (*types.SandboxProxyMap, bool) {
	for _, key := range rediskey.ReadKeysWithFallback(rediskey.SandboxProxy(sandboxID), rediskey.LegacySandboxProxy(sandboxID)) {
		proxyMap, err := l.getByPassProsyFromRedis(ctx, key)
		if err == nil && proxyMap != nil {
			proxyMap.HostIP = ResolveNodeIP(proxyMap.HostID, proxyMap.HostIP)
			return proxyMap, true
		}
		if isRouteReadStall(err) {
			// Redis is not answering: skip the second key.
			break
		}
	}
	return nil, false
}

// ProxyRouteGone reports whether both proxy keys are absent. Read errors mean
// "not gone".
//
//go:noinline
func ProxyRouteGone(ctx context.Context, sandboxID string) bool {
	keys := rediskey.ReadKeysWithFallback(rediskey.SandboxProxy(sandboxID), rediskey.LegacySandboxProxy(sandboxID))
	n, err := redis.Int64(redisReadFn("EXISTS", keys[0], keys[1]))
	reportRouteRead(err)
	if err != nil {
		log.G(ctx).Warnf("proxy route exists check %s: %v", sandboxID, err)
		return false
	}
	return n == 0
}

// LookupNode resolves a node by stable ID, then by IP.
func LookupNode(hostID, hostIP string) (*node.Node, bool) {
	hostID = strings.TrimSpace(hostID)
	if hostID != "" {
		if n, ok := GetNode(hostID); ok && n != nil {
			return n, true
		}
	}
	hostIP = strings.TrimSpace(hostIP)
	if hostIP != "" {
		return GetNodesByIp(hostIP)
	}
	return nil, false
}

// ResolveNodeIdentity refreshes a route's node ID and IP from the node view.
func ResolveNodeIdentity(hostID, hostIP string) (string, string) {
	hostID = strings.TrimSpace(hostID)
	hostIP = strings.TrimSpace(hostIP)
	if hostID != "" {
		if n, ok := GetNode(hostID); ok && n != nil && n.IP != "" {
			hostIP = n.IP
		}
	}
	if hostID == "" && hostIP != "" {
		if n, ok := GetNodesByIp(hostIP); ok && n != nil {
			hostID = n.ID()
		}
	}
	return hostID, hostIP
}

func GetInstanceInfoMap(ctx context.Context, insID string) (*types.InstanceInfoMap, bool) {
	for _, key := range rediskey.ReadKeysWithFallback(rediskey.InstanceInfo(insID), rediskey.LegacyInstanceInfo(insID)) {
		insMap, err := l.getInsInfoFromRedis(ctx, key)
		if err == nil && insMap != nil {
			return insMap, true
		}
	}
	return nil, false
}

func SetInstanceInfoMap(ctx context.Context, insInfo *types.InstanceInfoMap) error {
	return l.setInstanceInfoMapToRedis(ctx, rediskey.InstanceInfo(insInfo.InsID), insInfo)
}

func SetInstanceInfoField(ctx context.Context, insID string, kv ...string) error {
	fieldValues := []interface{}{}
	for i := 0; i < len(kv); i += 2 {
		fieldValues = append(fieldValues, kv[i], kv[i+1])
	}
	key := rediskey.InstanceInfo(insID)
	_, err := wrapredis.GetRedis().Do("HSET", redis.Args{key}.AddFlat(fieldValues)...)
	if err != nil {
		log.G(ctx).Errorf("redis set error, key: %s, err: %s", key, err)
		return err
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("SetInstanceInfoField:%s,%s", insID, utils.InterfaceToString(fieldValues))
	}
	return nil
}

func DeleteInstanceInfoMap(ctx context.Context, insID string) error {
	var firstErr error
	for _, key := range rediskey.DeleteKeys(rediskey.InstanceInfo(insID), rediskey.LegacyInstanceInfo(insID)) {
		if err := l.deleteKeyFromRedis(ctx, key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// deleteSandboxRouteKeyFn deletes one proxy route key. Indirection keeps the
// release-after-delete ordering testable without a live Redis.
var deleteSandboxRouteKeyFn = func(ctx context.Context, key string) error {
	return l.deleteKeyFromRedis(ctx, key)
}

// DeleteSandboxProxyMap removes a sandbox route and releases the owner index
// entries it still holds. Index release is best effort: a leftover entry only
// names an owner whose route is gone, which a later claim treats as stale.
func DeleteSandboxProxyMap(ctx context.Context, sandboxID string) error {
	// Read the claims before deleting the route, but release them only after
	// the route key is gone. Releasing first would leave a still-present route
	// with dial fields and no owner index, so a later sandbox could reuse that
	// address without evicting it.
	claims := currentRouteClaims(ctx, sandboxID)
	routeKey := rediskey.SandboxProxy(sandboxID)
	// Stable routing name (issue #2005): the route hash carries the sandbox's
	// name (if any). Read it before the hash goes away, then release the
	// pointer only while it still points at this sandbox (compare-and-delete,
	// see DelSandboxNameIfOwner) so a kill+recreate race cannot wipe the new
	// owner's mapping.
	if proxy, ok := GetSandboxProxyMap(ctx, sandboxID); ok && proxy != nil {
		if err := DelSandboxNameIfOwner(ctx, proxy.Name, sandboxID); err != nil {
			log.G(ctx).Errorf("delete sandbox name pointer for %s: %v", sandboxID, err)
		}
	}
	var firstErr error
	routeDeleted := false
	for _, key := range rediskey.DeleteKeys(routeKey, rediskey.LegacySandboxProxy(sandboxID)) {
		err := deleteSandboxRouteKeyFn(ctx, key)
		if key == routeKey && err == nil {
			routeDeleted = true
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if routeDeleted {
		releaseRouteClaims(ctx, claims)
	}
	PublishSandboxRouteInvalidate(ctx, sandboxID)
	return firstErr
}

func SetDescribeTask(ctx context.Context, taskInfo *types.DescribeTaskMap) error {
	return l.setDescribeTaskToRedis(ctx, rediskey.DescribeTask(taskInfo.TaskID), taskInfo)
}

func GetDescribeTask(ctx context.Context, taskID string) (*types.DescribeTaskMap, bool) {
	for _, key := range rediskey.ReadKeysWithFallback(rediskey.DescribeTask(taskID), rediskey.LegacyDescribeTask(taskID)) {
		taskInfo, err := l.getDescribeTaskFromRedis(ctx, key)
		if err == nil && taskInfo != nil {
			return taskInfo, true
		}
	}
	return nil, false
}

func SetTemplateImageJobPullProgress(ctx context.Context, progress *types.TemplateImageJobPullProgressMap) error {
	if progress == nil || progress.JobID == "" {
		return errors.New("template image job pull progress requires job id")
	}
	return l.setTemplateImageJobPullProgressToRedis(ctx, templateImageJobPullProgressKey(progress.JobID), progress)
}

func SetTemplateImageJobPullProgressNoTTL(ctx context.Context, progress *types.TemplateImageJobPullProgressMap) error {
	if progress == nil || progress.JobID == "" {
		return errors.New("template image job pull progress requires job id")
	}
	return l.setTemplateImageJobPullProgressFieldsToRedis(ctx, templateImageJobPullProgressKey(progress.JobID), progress)
}

func GetTemplateImageJobPullProgress(ctx context.Context, jobID string) (*types.TemplateImageJobPullProgressMap, bool) {
	if jobID == "" {
		return nil, false
	}
	progress, err := l.getTemplateImageJobPullProgressFromRedis(ctx, templateImageJobPullProgressKey(jobID))
	if err != nil || progress == nil {
		return nil, false
	}
	return progress, true
}

func DeleteTemplateImageJobPullProgress(ctx context.Context, jobID string) error {
	if jobID == "" {
		return nil
	}
	return l.deleteKeyFromRedis(ctx, templateImageJobPullProgressKey(jobID))
}

func RangeDBHost(index, size int, product string) ([]*node.Node, int) {
	l.lockSortedNodes.RLock()
	defer l.lockSortedNodes.RUnlock()
	clusterNodes, exists := l.sortedNodesByClusters[product]
	if !exists {

		clusterNodes = l.sortedNodesByClusters[constants.DefaultInstanceTypeName]
	}
	if clusterNodes == nil {
		return nil, 0
	}
	return clusterNodes.IndexByPage(index, size)
}

func MaxMvmLimit(n *node.Node) (num int64) {
	defer func() {
		if num == 0 {
			num = 3000
		}
	}()
	if n == nil {
		num = config.GetConfig().Scheduler.NodeMaxMvmNum
		return
	}
	num = n.MaxMvmLimit
	confNum := config.GetConfig().Scheduler.GetNodeMaxMvmNumConf(n.InstanceType).MvmNum
	if num <= 0 {

		num = confNum
	}

	return num
}

func RealMaxMvmLimit(n *node.Node) (num int64) {
	if n == nil {
		num = 0
		return
	}
	percent := config.GetConfig().Scheduler.GetNodeMaxMvmNumConf(n.InstanceType).MvmNumReserveNumPercent
	maxnum := MaxMvmLimit(n)

	return int64(math.Ceil(float64(maxnum) * percent))
}

func CreateConcurrentLimit(n *node.Node) (num int64) {
	defer func() {
		if num == 0 {
			num = 50
		}
	}()
	if n == nil {
		num = config.GetConfig().CubeletConf.CreateConcurrentLimit
		return
	}
	num = n.CreateConcurrentNum
	if num <= config.GetConfig().CubeletConf.CreateConcurrentLimit {
		num = config.GetConfig().CubeletConf.CreateConcurrentLimit
	}

	return num
}

func RealTimeCreateConcurrentLimit(n *node.Node) (num int64) {
	if n == nil {
		return 0
	}
	return n.RealTimeCreateNum
}

func LocalCreateConcurrentLimit(n *node.Node) (num int64) {
	if n == nil {
		return 0
	}
	return atomic.LoadInt64(&n.LocalCreateNum)
}

func IncrNodeConcurrent(n *node.Node) error {
	if n == nil {
		return nil
	}
	if cached, ok := getMutableNode(n); ok {
		cached.LocalCreateNumIncrBy(1)
		return nil
	}
	n.LocalCreateNumIncrBy(1)
	return nil
}

func DecrNodeConcurrent(n *node.Node) error {
	if n == nil {
		return nil
	}
	if cached, ok := getMutableNode(n); ok {
		cached.LocalCreateNumIncrBy(-1)
		return nil
	}
	n.LocalCreateNumIncrBy(-1)
	return nil
}

func getMutableNode(n *node.Node) (*node.Node, bool) {
	if n == nil {
		return nil, false
	}
	elem, ok := l.cache.Get(n.ID())
	if !ok {
		return nil, false
	}
	cached, ok := elem.(*node.Node)
	if !ok || cached == nil {
		return nil, false
	}
	return cached, true
}

func HealthyMasterNodes() (num int64) {
	defer func() {
		if num == 0 {
			num = 1
		}
	}()
	return atomic.LoadInt64(&l.totalSelfNodes)
}

func GetImageStateByNode(imageName string, nodeName string) *fwk.ImageStateSummary {
	state := l.locality.image(imageName)
	if state != nil && state.HasNode(nodeName) {
		return state
	}
	return nil
}

func RegisterTemplateReplica(templateID, nodeID string, sizeBytes int64) {
	if templateID == "" || nodeID == "" {
		return
	}
	l.locality.register(templateID, nodeID, sizeBytes)
}

func DeregisterTemplateReplica(templateID, nodeID string) {
	if templateID == "" || nodeID == "" {
		return
	}
	l.locality.deregister(templateID, nodeID)
}

func InvalidateImageState(imageName string) {
	if imageName == "" {
		return
	}
	l.locality.invalidateTemplate(imageName)
}
