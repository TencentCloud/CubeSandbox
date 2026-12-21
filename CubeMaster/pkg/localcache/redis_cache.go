// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// errEmptyHostIP marks a cache hit without HostIP.
var errEmptyHostIP = errors.New("get empty HostIP")

type RedisNodeInfo struct {
	InsID string `json:"InstanceID" redis:"ins_id"`

	QuotaCpuUsage int64 `json:"QuotaCpuUsage" redis:"quota_cpu_usage"`

	QuotaMemUsage int64 `json:"QuotaMemUsage" redis:"quota_mem_mb_usage"`

	CpuUtil float64 `json:"CpuUtil" redis:"cpu_util"`

	CpuLoadUsage float64 `json:"CpuLoadUsage" redis:"cpu_load_usage"`

	MemUsage int64 `json:"MemUsage" redis:"mem_load_mb_usage"`

	DataDiskUsagePer    float64 `json:"DataDiskUsagePer" redis:"data_disk_usage_per"`
	StorageDiskUsagePer float64 `json:"StorageDiskUsagePer" redis:"storage_disk_usage_per"`
	SysDiskUsagePer     float64 `json:"SysDiskUsagePer" redis:"sys_disk_usage_per"`

	MvmNum int64 `json:"mvm_num" redis:"mvm_num"`

	MetricUpdate string `json:"MetricUpdateAt" redis:"update_at"`

	RealTimeCreateNum int64 `json:"RealTimeCreateNum,omitempty" redis:"realtime_create_num"`

	NICQueues int64 `json:"nic_queues,omitempty" redis:"nic_queues"`
}

// NodeMetric is the in-API-process view of a cubelet's resource report.
// It is shared by the heartbeat handler and Redis fan-out so all paths
// agree on field semantics. All numeric fields use the same units as
// RedisNodeInfo (milli-cpu, MB, 0~100 percent) so cross-replica scheduling
// stays stable regardless of whether a master saw the cubelet directly or
// learned about it through Redis.
//
// HasAllocated and HasDisk distinguish "cubelet reported zero" from
// "cubelet did not report this group". Without these flags an empty
// section in a heartbeat would clobber the previous valid values in
// Redis, because HSET cannot tell apart "set to zero" from "leave
// untouched". The two flags map 1:1 to the Allocated / DiskUsage sub
// structures on UpdateNodeStatusRequest, so a partial heartbeat
// (allocated-only, disk-only, or anything in between) round-trips
// without corrupting the other group's prior state.
type NodeMetric struct {
	NodeID     string
	MetricTime time.Time

	HasAllocated  bool
	MilliCPUUsage int64
	MemoryMBUsage int64
	MvmNum        int64
	NicQueues     int64

	HasDisk             bool
	DataDiskUsagePer    float64
	StorageDiskUsagePer float64
	SysDiskUsagePer     float64
}

const (
	templateImageJobPullProgressExpireSeconds = int64(time.Hour / time.Second)
	templateImageJobPullProgressSetScript     = `
redis.call('HSET', KEYS[1], unpack(ARGV, 2))
redis.call('EXPIRE', KEYS[1], ARGV[1])
return 1
`
)

func templateImageJobPullProgressKey(jobID string) string {
	return "template_image_job_pull_progress" + ":" + jobID
}

func templateImageJobPullProgressSetArgs(key string, progress *types.TemplateImageJobPullProgressMap) redis.Args {
	return redis.Args{
		templateImageJobPullProgressSetScript,
		1,
		key,
		templateImageJobPullProgressExpireSeconds,
	}.AddFlat(progress)
}

// WriteNodeMetric persists a cubelet-reported metric snapshot to Redis so
// all cubemaster replicas converge on the same view through their existing
// loopUpdateMetric tick. We deliberately overwrite update_at with the
// server-side timestamp passed in (which the heartbeat handler clamps to
// time.Now()) so clock skew on individual cubelets cannot push entries
// past or stall the MetricUpdateTimeout filter.
func WriteNodeMetric(ctx context.Context, m *NodeMetric) error {
	if m == nil || m.NodeID == "" {
		return errors.New("WriteNodeMetric: node id required")
	}
	if !m.HasAllocated && !m.HasDisk {
		// Nothing to do: cubelet reported neither group, and writing
		// just an update_at would falsely refresh MetricUpdate while
		// the underlying values are stale.
		return nil
	}
	updateAt, err := m.MetricTime.MarshalText()
	if err != nil {
		return fmt.Errorf("marshal metric time: %w", err)
	}
	// Enumerate only the groups the cubelet actually reported. AddFlat
	// of RedisNodeInfo would emit zero values for every untagged field
	// and would also clobber RealTimeCreateNum / CpuUtil that this
	// heartbeat never measured, so we hand-build the HSET field list.
	fields := []interface{}{
		"ins_id", m.NodeID,
		"update_at", string(updateAt),
	}
	if m.HasAllocated {
		fields = append(fields,
			"quota_cpu_usage", m.MilliCPUUsage,
			"quota_mem_mb_usage", m.MemoryMBUsage,
			"mvm_num", m.MvmNum,
			"nic_queues", m.NicQueues,
		)
	}
	if m.HasDisk {
		fields = append(fields,
			"data_disk_usage_per", m.DataDiskUsagePer,
			"storage_disk_usage_per", m.StorageDiskUsagePer,
			"sys_disk_usage_per", m.SysDiskUsagePer,
		)
	}
	conn := wrapredis.GetRedis()
	ttl := nodeMetricTTLSec()
	key := rediskey.NodeMetric(m.NodeID)
	if _, err := conn.Do("HSET", redis.Args{key}.Add(fields...)...); err != nil {
		log.G(ctx).Errorf("WriteNodeMetric HSET %s failed: %v", key, err)
		return err
	}
	// Refresh a safety TTL on every heartbeat so offline nodes expire
	// instead of lingering forever; live nodes keep refreshing it.
	if ttl > 0 {
		if _, err := conn.Do("EXPIRE", key, ttl); err != nil {
			log.G(ctx).Errorf("WriteNodeMetric EXPIRE %s failed: %v", key, err)
		}
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("WriteNodeMetric: %+v", m)
	}
	return nil
}

// nodeMetricTTLSec returns the configured node-metric safety TTL in seconds.
func nodeMetricTTLSec() int {
	if c := config.GetConfig().RedisConf; c != nil {
		return c.NodeMetricTTLSec
	}
	return 0
}

// sandboxProxyTTLSec returns the configured sandbox-proxy safety TTL in seconds.
func sandboxProxyTTLSec() int {
	if c := config.GetConfig().RedisConf; c != nil {
		return c.SandboxProxyTTLSec
	}
	return 0
}

// getNodeMetricWithFallback reads a node metric following the migration read
// order (new key first, legacy bare-id fallback during the dual phase).
func (l *local) getNodeMetricWithFallback(ctx context.Context, nodeID string) (*node.Node, bool, error) {
	var lastErr error
	for _, key := range rediskey.ReadKeysWithFallback(rediskey.NodeMetric(nodeID), rediskey.LegacyNodeMetric(nodeID)) {
		n, found, err := l.getNodeMetricFromRedis(ctx, key)
		if err != nil {
			lastErr = err
			continue
		}
		if found {
			return n, true, nil
		}
	}
	return nil, false, lastErr
}

// UpdateNodeMetricInProcess pushes a metric directly into the receiving
// cubemaster's local cache so scheduling on this replica does not have to
// wait for the next Redis tick. Only the groups marked present on the
// NodeMetric (HasAllocated / HasDisk) are written; other fields keep
// whatever value the previous Redis tick or heartbeat installed, which
// preserves the partial-update semantics the Redis writer relies on.
//
// Returns an error if the node is unknown to this replica (which is
// normal during cold start and will self-heal when reload syncs the
// registration table).
func UpdateNodeMetricInProcess(m *NodeMetric) error {
	if m == nil {
		return errors.New("UpdateNodeMetricInProcess: nil metric")
	}
	if m.NodeID == "" {
		return errors.New("UpdateNodeMetricInProcess: node id required")
	}
	if !m.HasAllocated && !m.HasDisk {
		return nil
	}
	v, exist := l.cache.Get(m.NodeID)
	if !exist {
		return fmt.Errorf("item %s doesn't exist", m.NodeID)
	}
	old, ok := v.(*node.Node)
	if !ok || old == nil {
		return fmt.Errorf("cache entry for %s is not a *node.Node", m.NodeID)
	}
	l.lockMetaData.Lock()
	defer l.lockMetaData.Unlock()
	old.MetricUpdate = m.MetricTime
	old.MetricLocalUpdateAt = time.Now().Local()
	if m.HasAllocated {
		old.QuotaCpuUsage = m.MilliCPUUsage
		old.QuotaMemUsage = m.MemoryMBUsage
		old.MvmNum = m.MvmNum
		old.NicQueues = m.NicQueues
	}
	if m.HasDisk {
		old.DataDiskUsagePer = m.DataDiskUsagePer
		old.StorageDiskUsagePer = m.StorageDiskUsagePer
		old.SysDiskUsagePer = m.SysDiskUsagePer
	}
	return nil
}

func (l *local) loadMetricFromRedis() error {
	elems := l.cache.Items()
	for k := range elems {
		if tmpNode, found, err := l.getNodeMetricWithFallback(context.Background(), k); found && err == nil {
			if err := l.updateNodeMetric(tmpNode); err != nil {

				CubeLog.WithContext(context.Background()).Warnf("updateMetric fail:%v", err)
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (l *local) loopUpdateMetric(ctx context.Context) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	checkDeadline := time.Now().Add(config.GetConfig().Common.SyncMetricDataInterval)
	for {
		select {
		case <-ticker.C:
			recov.WithRecover(func() {
				if checkDeadline.After(time.Now()) {

					return
				}
				defer func() {
					checkDeadline = time.Now().Add(config.GetConfig().Common.SyncMetricDataInterval)
				}()
				// Keep the loop's base context immutable. Reassigning ctx here would
				// create an unbounded valueCtx chain (one layer per metric tick),
				// making every later ctx.Value/Done lookup increasingly expensive.
				metricCtx := context.WithValue(ctx, CubeLog.KeyRequestID, uuid.New().String())
				elems := l.cache.Items()
				for k := range elems {
					if tmpNode, found, err := l.getNodeMetricWithFallback(metricCtx, k); found && err == nil {
						if err := l.updateNodeMetric(tmpNode); err != nil {

							CubeLog.WithContext(context.Background()).Fatalf("updateMetric fail:%v", err)
						}
					}
				}
			}, func(panicError interface{}) {
				checkDeadline = time.Now().Add(config.GetConfig().Common.SyncMetricDataInterval)
				CubeLog.WithContext(context.Background()).Fatalf("loopUpdateMetric panic:%v", panicError)
			})
		case <-ctx.Done():
			return
		}
	}
}

func (l *local) getNodeMetricFromRedis(ctx context.Context, key string) (*node.Node, bool, error) {
	values, err := redis.Values(wrapredis.GetRedis().Do("HGETALL", key))
	if err != nil {
		CubeLog.WithContext(ctx).Fatalf("getNodeMetricFromRedis %s err:%s", key, err)
		return nil, false, err
	}
	if len(values) == 0 {
		CubeLog.WithContext(ctx).Warnf("redis hgetall empty, key: %s", key)
		return nil, false, nil
	}

	redisNode := &RedisNodeInfo{}
	if err := redis.ScanStruct(values, redisNode); err != nil {
		CubeLog.WithContext(ctx).Errorf("redis scanStruct error, key: %s, err: %s,values:%v", key, err, values)
		return nil, true, err
	}
	n := &node.Node{}
	n.InsID = redisNode.InsID
	n.QuotaCpuUsage = redisNode.QuotaCpuUsage
	n.QuotaMemUsage = redisNode.QuotaMemUsage
	n.CpuUtil = redisNode.CpuUtil
	n.CpuLoadUsage = redisNode.CpuLoadUsage
	n.MemUsage = redisNode.MemUsage
	n.DataDiskUsagePer = redisNode.DataDiskUsagePer
	n.StorageDiskUsagePer = redisNode.StorageDiskUsagePer
	n.SysDiskUsagePer = redisNode.SysDiskUsagePer
	n.MvmNum = redisNode.MvmNum
	n.MetricUpdate.UnmarshalText([]byte(redisNode.MetricUpdate))
	n.RealTimeCreateNum = redisNode.RealTimeCreateNum
	n.NicQueues = redisNode.NICQueues
	if log.IsDebug() {
		CubeLog.WithContext(ctx).Debugf("getNodeMetricFromRedis:%+v", utils.InterfaceToString(redisNode))
	}
	return n, true, nil
}

func (l *local) getByPassProsyFromRedis(ctx context.Context, key string) (*types.SandboxProxyMap, error) {
	mapvalues, err := redis.StringMap(redisReadFn("HGETALL", key))
	reportRouteRead(err)
	if err != nil {
		if errors.Is(err, redis.ErrNil) {
			log.G(ctx).Debugf("no such key in redis:%s", key)
			return nil, nil
		}
		log.G(ctx).Warnf("getByPassProsyFromRedis %s err:%s", key, err)
		return nil, err
	}
	log.G(ctx).Debugf("getByPassProsyFromRedis:%s", key)
	if len(mapvalues) == 0 {
		log.G(ctx).Warnf("redis get empty, key: %s", key)
		return nil, nil
	}

	nodeIdIp := &types.SandboxProxyMap{}
	if ip, ok := mapvalues["HostIP"]; ok {
		nodeIdIp.HostIP = ip
		delete(mapvalues, "HostIP")
	} else {
		log.G(ctx).Warnf("redis get empty, key: %s", key)
		return nil, errEmptyHostIP
	}
	if hostID, ok := mapvalues["HostID"]; ok {
		nodeIdIp.HostID = hostID
		delete(mapvalues, "HostID")
	}
	if createAt, ok := mapvalues["CreatedAt"]; ok {
		nodeIdIp.CreatedAt = createAt
		delete(mapvalues, "CreatedAt")
	}
	// Accept a pre-existing value. Writers omit this field because older
	// readers treat unrecognized hash fields as host-port mappings.
	if port, ok := mapvalues["SandboxPort"]; ok {
		nodeIdIp.SandboxPort = port
		delete(mapvalues, "SandboxPort")
	}
	if sandboxIP, ok := mapvalues["SandboxIP"]; ok {
		nodeIdIp.SandboxIP = sandboxIP
		delete(mapvalues, "SandboxIP")
	}
	if v, ok := mapvalues["AllowPublicTraffic"]; ok {
		// Missing field on legacy entries is treated as the historical
		// default (true / publicly reachable).
		nodeIdIp.AllowPublicTraffic, _ = strconv.ParseBool(v)
		delete(mapvalues, "AllowPublicTraffic")
	} else {
		nodeIdIp.AllowPublicTraffic = true
	}
	if v, ok := mapvalues["TrafficAccessToken"]; ok {
		nodeIdIp.TrafficAccessToken = v
		delete(mapvalues, "TrafficAccessToken")
	}
	if v, ok := mapvalues["MaskRequestHost"]; ok {
		nodeIdIp.MaskRequestHost = v
		delete(mapvalues, "MaskRequestHost")
	}
	if v, ok := mapvalues["Name"]; ok {
		nodeIdIp.Name = strings.TrimSpace(v)
		delete(mapvalues, "Name")
	}

	if len(mapvalues) == 0 {
		log.G(ctx).Warnf("key: %s,has no ContainerToHostPorts", key)
		return nodeIdIp, nil
	}
	nodeIdIp.ContainerToHostPorts = mapvalues
	if log.IsDebug() {
		log.G(ctx).Debugf("getByPassProsyFromRedis:%+v", nodeIdIp)
	}
	return nodeIdIp, nil
}

func (l *local) getInsInfoFromRedis(ctx context.Context, key string) (*types.InstanceInfoMap, error) {
	values, err := redis.Values(wrapredis.GetRedis().Do("HGETALL", key))
	if err != nil {
		if errors.Is(err, redis.ErrNil) {
			log.G(ctx).Debugf("no such key in redis:%s", key)
			return nil, nil
		}
		CubeLog.WithContext(ctx).Fatalf("getInsInfoFromRedis %s err:%s", key, err)
		return nil, err
	}
	if len(values) == 0 {
		CubeLog.WithContext(ctx).Warnf("redis hgetall empty, key: %s", key)
		return nil, nil
	}

	redisIns := &types.InstanceInfoMap{}
	if err := redis.ScanStruct(values, redisIns); err != nil {
		CubeLog.WithContext(ctx).Errorf("redis scanStruct error, key: %s, err: %s,values:%v", key, err, values)
		return nil, err
	}
	return redisIns, nil
}

func (l *local) setInstanceInfoMapToRedis(ctx context.Context, key string, info *types.InstanceInfoMap) (err error) {
	start := time.Now()
	defer func() {
		traceRedis(ctx, "Create", "HSET", key, start, err)
	}()
	_, err = wrapredis.GetRedis().Do("HSET", redis.Args{key}.AddFlat(info)...)
	if err != nil {
		log.G(ctx).Errorf("redis set error, key: %s, err: %s", key, err)
		return err
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("setInstanceInfoMapToRedis:%s:%s", key, utils.InterfaceToString(info))
	}
	return nil
}

// replaceSandboxRouteScript writes a route Hash in one atomic step. It deletes
// the dial fields (SandboxIP and numeric container-port fields) the new route
// does not carry, clears HostID when asked, HSETs the new fields and refreshes
// the safety TTL. A bare HSET merge would keep a dropped port's old host port
// in the Hash, and CubeProxy dials whatever dial field it finds.
//
// KEYS[1] route key; ARGV[1] TTL seconds (0: none); ARGV[2] "1" to clear
// HostID; ARGV[3..] field/value pairs. Returns the number of fields deleted.
const replaceSandboxRouteScript = `
local keep = {}
for i = 3, #ARGV, 2 do keep[ARGV[i]] = true end
local del = {}
for _, k in ipairs(redis.call('HKEYS', KEYS[1])) do
  if (k == 'SandboxIP' or string.match(k, '^%d+$')) and not keep[k] then del[#del + 1] = k end
end
if ARGV[2] == '1' then del[#del + 1] = 'HostID' end
if #del > 0 then redis.call('HDEL', KEYS[1], unpack(del)) end
redis.call('HSET', KEYS[1], unpack(ARGV, 3))
local ttl = tonumber(ARGV[1])
if ttl and ttl > 0 then redis.call('EXPIRE', KEYS[1], ttl) end
return #del
`

// setByPassProsyToRedis replaces the route stored at key with byPassProsy.
// Identity and access fields absent from byPassProsy are left in place; dial
// fields absent from it are removed.
func (l *local) setByPassProsyToRedis(ctx context.Context, key string, byPassProsy *types.SandboxProxyMap) (err error) {
	start := time.Now()
	defer func() {
		traceRedis(ctx, "Create", "EVAL", key, start, err)
	}()

	fieldValues := []interface{}{
		"HostIP", byPassProsy.HostIP,
		"CreatedAt", byPassProsy.CreatedAt,
		// Always written so CubeProxy can distinguish "explicit public" from
		// a legacy entry written before this field existed (legacy → field
		// missing → treated as public).
		"AllowPublicTraffic", strconv.FormatBool(byPassProsy.AllowPublicTraffic),
	}
	if byPassProsy.HostID != "" {
		fieldValues = append(fieldValues, "HostID", byPassProsy.HostID)
	}
	if byPassProsy.SandboxIP != "" {
		fieldValues = append(fieldValues, "SandboxIP", byPassProsy.SandboxIP)
	}
	if byPassProsy.TrafficAccessToken != "" {
		fieldValues = append(fieldValues, "TrafficAccessToken", byPassProsy.TrafficAccessToken)
	}
	if byPassProsy.MaskRequestHost != "" {
		fieldValues = append(fieldValues, "MaskRequestHost", byPassProsy.MaskRequestHost)
	}
	if name := strings.TrimSpace(byPassProsy.Name); name != "" {
		fieldValues = append(fieldValues, "Name", name)
	}
	for k, v := range byPassProsy.ContainerToHostPorts {
		fieldValues = append(fieldValues, k, v)
	}
	// Clear HostID when absent so readers never observe a new HostIP paired
	// with a stale HostID from a previous node. The safety TTL keeps a missed
	// DEL on teardown from leaving a stale route forever; normal teardown
	// still removes the key explicitly.
	clearHostID := "0"
	if byPassProsy.HostID == "" {
		clearHostID = "1"
	}
	args := redis.Args{replaceSandboxRouteScript, 1, key, sandboxProxyTTLSec(), clearHostID}.AddFlat(fieldValues)
	if _, err = wrapredis.GetRedis().Do("EVAL", args...); err != nil {
		log.G(ctx).Errorf("redis replace route error, key: %s, err: %s", key, err)
		return err
	}
	// Stable routing name (issue #2005): publish the name→sandbox_id pointer
	// after the route hash is in place. It is a separate write because the
	// name key lives in a different Redis Cluster slot than the proxy hash
	// (one EVAL cannot touch both). No TTL by design: a stale pointer can
	// only name a dead sandbox, which resolves through the route-miss path
	// to the same 502 as a missing route, whereas a TTL would cut off a LIVE
	// sandbox's name routing with no wake path to recover it (the proxy hash
	// has that recovery via /idle/wake, the name pointer does not). NX keeps
	// the first owner: a late create retry for the same sandbox re-runs this
	// write and is tolerated below (same id, rebuild replay), while a
	// different sandbox losing the race surfaces as a conflict error instead
	// of silently stealing the name.
	if name := byPassProsy.Name; name != "" {
		nameKey := rediskey.SandboxName(name)
		set, setErr := wrapredis.GetRedis().Do("SET", nameKey, byPassProsy.SandboxID, "NX")
		if setErr != nil {
			log.G(ctx).Errorf("redis set sandbox name pointer error, key: %s, err: %s", nameKey, setErr)
			return setErr
		}
		if set == nil {
			// NX lost: either a rebuild replay of this same sandbox or a
			// concurrent different sandbox holding the name.
			owner, getErr := wrapredis.GetRedis().Do("GET", nameKey)
			if getErr != nil {
				log.G(ctx).Errorf("redis read sandbox name pointer error, key: %s, err: %s", nameKey, getErr)
				return getErr
			}
			var ownerStr string
			switch v := owner.(type) {
			case string:
				ownerStr = v
			case []byte:
				ownerStr = string(v)
			}
			if ownerStr != byPassProsy.SandboxID {
				// The pointer may be left over from a sandbox destroyed before
				// this fix (or a missed cleanup). If the old owner has no route
				// hash left, reclaim the pointer with compare-and-swap; a live
				// owner keeps its route hash and wins the conflict.
				routeExists := int64(0)
				if ownerStr != "" {
					exists, existsErr := redis.Int64(wrapredis.GetRedis().Do("EXISTS", rediskey.SandboxProxy(ownerStr)))
					if existsErr != nil {
						log.G(ctx).Errorf("redis check stale sandbox name owner route error, key: %s, owner: %s, err: %s", nameKey, ownerStr, existsErr)
						return existsErr
					}
					routeExists = exists
				}
				if routeExists > 0 {
					return fmt.Errorf("%w: %q already routed to %s", ErrSandboxNameInUse, name, ownerStr)
				}
				replaced, replaceErr := wrapredis.GetRedis().Do("EVAL", replaceStaleSandboxNameScript, 1, nameKey, ownerStr, byPassProsy.SandboxID)
				if replaceErr != nil {
					log.G(ctx).Errorf("redis reclaim stale sandbox name pointer error, key: %s, err: %s", nameKey, replaceErr)
					return replaceErr
				}
				if n, _ := redis.Int(replaced, nil); n != 1 {
					return fmt.Errorf("%w: %q already routed to %s", ErrSandboxNameInUse, name, ownerStr)
				}
			}
		}
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("setByPassProsyToRedis:%s,%s", key, fieldValues)
	}
	return nil
}

// ErrSandboxNameInUse reports that the stable routing name is already held by
// a live sandbox route. Callers map it to a 409 conflict.
var ErrSandboxNameInUse = errors.New("sandbox name already in use")

// replaceStaleSandboxNameScript swaps the name pointer only while it still
// points at the expected stale owner, so a concurrent winner is not overwritten.
const replaceStaleSandboxNameScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[2])
  return 1
end
return 0
`

// delSandboxNameIfOwnerScript deletes the name→sandbox_id pointer only when
// it still points at the deleting sandbox. A blind DEL would break the
// kill+recreate race where the recreate wrote the name for a NEW sandbox
// before the old sandbox's destroy completes: the destroy would wipe the
// new owner's mapping and kill its stable URL. A leftover pointer (missed
// delete) is safe: it names a dead sandbox and resolves to the same 502 as
// a missing route.
const delSandboxNameIfOwnerScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// DelSandboxNameIfOwner releases the stable routing name pointer held by
// sandboxID, if it is still the owner. Best-effort: callers log failures.
func DelSandboxNameIfOwner(ctx context.Context, name, sandboxID string) error {
	if name == "" || sandboxID == "" {
		return nil
	}
	key := rediskey.SandboxName(name)
	start := time.Now()
	var err error
	defer func() {
		traceRedis(ctx, "Delete", "EVAL", key, start, err)
	}()
	_, err = wrapredis.GetRedis().Do("EVAL", delSandboxNameIfOwnerScript, 1, key, sandboxID)
	if err != nil {
		log.G(ctx).Errorf("redis del sandbox name pointer error, key: %s, err: %s", key, err)
	}
	return err
}

func (l *local) setDescribeTaskToRedis(ctx context.Context, key string, taskInfo *types.DescribeTaskMap) (err error) {
	start := time.Now()
	conn := wrapredis.GetRedis()
	defer func() {
		traceRedis(ctx, "Create", "HSET", key, start, err)
	}()
	defer func() {
		if err == nil {
			_, err := conn.Do("EXPIRE", key, config.GetConfig().Common.DescribeTaskExpireTime)
			if err != nil {
				log.G(ctx).Errorf("redis EXPIRE error, key: %s, err: %s", key, err)
			}
		}
	}()
	_, err = conn.Do("HSET", redis.Args{key}.AddFlat(taskInfo)...)
	if err != nil {
		log.G(ctx).Errorf("redis set error, key: %s, err: %s", key, err)
		return err
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("setDescribeTaskToRedis:%s:%s", key, utils.InterfaceToString(taskInfo))
	}
	return nil
}

func (l *local) getDescribeTaskFromRedis(ctx context.Context, key string) (*types.DescribeTaskMap, error) {
	values, err := redis.Values(wrapredis.GetRedis().Do("HGETALL", key))
	if err != nil {
		if errors.Is(err, redis.ErrNil) {
			log.G(ctx).Debugf("no such key in redis:%s", key)
			return nil, nil
		}
		CubeLog.WithContext(ctx).Fatalf("getDescribeTaskFromRedis %s err:%s", key, err)
		return nil, err
	}
	if len(values) == 0 {
		CubeLog.WithContext(ctx).Warnf("redis hgetall empty, key: %s", key)
		return nil, nil
	}

	taskInfo := &types.DescribeTaskMap{}
	if err := redis.ScanStruct(values, taskInfo); err != nil {
		CubeLog.WithContext(ctx).Errorf("redis scanStruct error, key: %s, err: %s,values:%v", key, err, values)
		return nil, err
	}
	return taskInfo, nil
}

func (l *local) setTemplateImageJobPullProgressToRedis(ctx context.Context, key string, progress *types.TemplateImageJobPullProgressMap) (err error) {
	start := time.Now()
	defer traceRedis(ctx, "Create", "EVAL", key, start, err)
	_, err = wrapredis.GetRedis().Do("EVAL", templateImageJobPullProgressSetArgs(key, progress)...)
	if err != nil {
		log.G(ctx).Warnf("redis set template image job pull progress error, key: %s, err: %s", key, err)
		return err
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("setTemplateImageJobPullProgressToRedis:%s:%s", key, utils.InterfaceToString(progress))
	}
	return nil
}

func (l *local) setTemplateImageJobPullProgressFieldsToRedis(ctx context.Context, key string, progress *types.TemplateImageJobPullProgressMap) (err error) {
	start := time.Now()
	defer traceRedis(ctx, "Create", "HSET", key, start, err)
	_, err = wrapredis.GetRedis().Do("HSET", redis.Args{key}.AddFlat(progress)...)
	if err != nil {
		log.G(ctx).Warnf("redis update template image job pull progress error, key: %s, err: %s", key, err)
		return err
	}
	if log.IsDebug() {
		log.G(ctx).Debugf("setTemplateImageJobPullProgressFieldsToRedis:%s:%s", key, utils.InterfaceToString(progress))
	}
	return nil
}

func (l *local) getTemplateImageJobPullProgressFromRedis(ctx context.Context, key string) (*types.TemplateImageJobPullProgressMap, error) {
	values, err := redis.Values(wrapredis.GetRedis().Do("HGETALL", key))
	if err != nil {
		if errors.Is(err, redis.ErrNil) {
			log.G(ctx).Debugf("no such key in redis:%s", key)
			return nil, nil
		}
		log.G(ctx).Warnf("getTemplateImageJobPullProgressFromRedis %s err:%s", key, err)
		return nil, err
	}
	if len(values) == 0 {
		log.G(ctx).Debugf("redis hgetall empty, key: %s", key)
		return nil, nil
	}

	progress := &types.TemplateImageJobPullProgressMap{}
	if err := redis.ScanStruct(values, progress); err != nil {
		log.G(ctx).Warnf("redis scanStruct template image job pull progress error, key: %s, err: %s, values:%v", key, err, values)
		return nil, err
	}
	return progress, nil
}

func (l *local) deleteKeyFromRedis(ctx context.Context, key string) (err error) {
	start := time.Now()
	defer func() {
		traceRedis(ctx, "Delete", "DEL", key, start, err)
	}()
	_, err = wrapredis.GetRedis().Do("DEL", key)
	if err != nil {
		log.G(ctx).Errorf("redis del error, key: %s, err: %s", key, err)
		return err
	}

	return nil
}

func traceRedis(ctx context.Context, action, redisOp, key string, start time.Time, err error) {
	cost := time.Since(start)
	baseRt := CubeLog.GetTraceInfo(ctx).DeepCopy()
	baseRt.Callee = constants.Redis
	baseRt.Action = action
	baseRt.CalleeAction = redisOp
	baseRt.InstanceID = key
	baseRt.Cost = cost
	baseRt.RetCode = int64(errorcode.ErrorCode_Success)
	if err != nil {
		baseRt.RetCode = int64(errorcode.ErrorCode_DBError)
	}
	CubeLog.Trace(baseRt)
}
