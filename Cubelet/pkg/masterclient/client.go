// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package masterclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	cubeletnodemeta "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubelet/nodemeta"
	corev1 "k8s.io/api/core/v1"
)

type ResourceSnapshot struct {
	MilliCPU int64 `json:"milli_cpu,omitempty"`
	MemoryMB int64 `json:"memory_mb,omitempty"`
}

// ComponentVersion describes the version of a single component installed on
// this node. Reported to CubeMaster on register and heartbeat. Source is one
// of "manifest" | "binary" | "file" | "component-json".
type ComponentVersion struct {
	Component string `json:"component"`
	Version   string `json:"version,omitempty"`
	Commit    string `json:"commit,omitempty"`
	BuildTime string `json:"build_time,omitempty"`
	Source    string `json:"source,omitempty"`
	Variant   string `json:"variant,omitempty"` // kernel: bm|pvm
}

// HostFacts describes the static host-level identity (CPU feature set, running
// host kernel, KVM ABI version) used by the control plane to judge whether a
// snapshot created on one node can be restored on another. Distinct from the
// guest-environment component Versions.
type HostFacts struct {
	CPUVendor             string `json:"cpu_vendor,omitempty"`
	CPUModel              string `json:"cpu_model,omitempty"`
	CPUIDHash             string `json:"cpuid_hash,omitempty"`
	HostKernelRelease     string `json:"host_kernel_release,omitempty"`
	HostKernelFingerprint string `json:"host_kernel_fingerprint,omitempty"`
	KVMAPIVersion         int    `json:"kvm_api_version,omitempty"`
	KVMModuleFingerprint  string `json:"kvm_module_fingerprint,omitempty"`
	KVMModuleTaint        string `json:"kvm_module_taint,omitempty"`
	KVMModuleScanned      bool   `json:"kvm_module_scanned,omitempty"`
	// Physical machine capacity, distinct from the quota-carrying Capacity.
	CPUCount   int64 `json:"cpu_count,omitempty"`
	MemTotalMB int64 `json:"mem_total_mb,omitempty"`
	// Effective host.quota overcommit factors used when mcpu_limit / mem_limit
	// are unset (historical defaults 2.0 / 1.25). CubeOps drift checks consume
	// these so a non-default factor does not look like a permanent push miss.
	CpuOvercommitFactor float64 `json:"cpu_overcommit_factor,omitempty"`
	MemOvercommitFactor float64 `json:"mem_overcommit_factor,omitempty"`
}

type RegisterNodeRequest struct {
	RequestID           string              `json:"requestID,omitempty"`
	NodeID              string              `json:"node_id,omitempty"`
	HostIP              string              `json:"host_ip,omitempty"`
	GRPCPort            int                 `json:"grpc_port,omitempty"`
	Labels              map[string]string   `json:"labels,omitempty"`
	Capacity            ResourceSnapshot    `json:"capacity,omitempty"`
	Allocatable         ResourceSnapshot    `json:"allocatable,omitempty"`
	InstanceType        string              `json:"instance_type,omitempty"`
	ClusterLabel        string              `json:"cluster_label,omitempty"`
	QuotaCPU            int64               `json:"quota_cpu,omitempty"`
	QuotaMemMB          int64               `json:"quota_mem_mb,omitempty"`
	CreateConcurrentNum int64               `json:"create_concurrent_num,omitempty"`
	MaxMvmNum           int64               `json:"max_mvm_num,omitempty"`
	PausedReleaseRatio  *float64            `json:"paused_release_ratio,omitempty"`
	Versions            []ComponentVersion  `json:"versions,omitempty"`
	InventoryIncomplete bool                `json:"inventory_incomplete,omitempty"`
	HostFacts           *HostFacts          `json:"host_facts,omitempty"`
	GlobalEgress        *GlobalEgressReport `json:"global_egress,omitempty"`
}

// GlobalEgressReport summarizes the node's currently applied platform-wide
// global egress policy for CubeOps revision-based convergence tracking.
type GlobalEgressReport struct {
	AppliedRevision int64  `json:"applied_revision,omitempty"`
	DenyCount       int    `json:"deny_count,omitempty"`
	AllowCount      int    `json:"allow_count,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// QuotaReport is the node's effective quota, reported on register and heartbeat.
type QuotaReport struct {
	MilliCPU            int64 `json:"milli_cpu"`
	MemMB               int64 `json:"mem_mb"`
	MaxMvmNum           int64 `json:"max_mvm_num"`
	CreateConcurrentNum int64 `json:"create_concurrent_num"`
	// PausedReleaseRatio mirrors the dynamicconf value (nil = wire compat only).
	PausedReleaseRatio *float64 `json:"paused_release_ratio,omitempty"`
}

type UpdateNodeStatusRequest struct {
	RequestID      string                           `json:"requestID,omitempty"`
	Conditions     []corev1.NodeCondition           `json:"conditions,omitempty"`
	Images         []cubeletnodemeta.ContainerImage `json:"images,omitempty"`
	LocalTemplates []cubeletnodemeta.LocalTemplate  `json:"local_templates,omitempty"`
	HeartbeatTime  time.Time                        `json:"heartbeat_time,omitempty"`

	Allocated  *AllocatedResources `json:"allocated,omitempty"`
	DiskUsage  *DiskUsage          `json:"disk_usage,omitempty"`
	MetricTime time.Time           `json:"metric_time,omitempty"`

	// Load is the host's physical load; nil = no fresh reading this
	// heartbeat (first sample, counter reset, or read failure). The
	// scheduler must treat nil as "unknown load", not zero load.
	Load           *LoadMetrics `json:"load,omitempty"`
	LoadMetricTime time.Time    `json:"load_metric_time,omitempty"`

	// Quota is the current effective quota; nil = not reported.
	Quota *QuotaReport `json:"quota,omitempty"`

	Versions            []ComponentVersion  `json:"versions,omitempty"`
	InventoryIncomplete bool                `json:"inventory_incomplete,omitempty"`
	HostFacts           *HostFacts          `json:"host_facts,omitempty"`
	GlobalEgress        *GlobalEgressReport `json:"global_egress,omitempty"`
}

// AllocatedResources represents sandbox-quota resources already committed by
// this cubelet, aggregated across all good-state sandboxes.
//
// Field naming aligns with CubeMaster's Redis HSET schema (RedisNodeInfo).
type AllocatedResources struct {
	MilliCPU      int64 `json:"milli_cpu,omitempty"`
	MemoryMB      int64 `json:"memory_mb,omitempty"`
	MvmNum        int64 `json:"mvm_num,omitempty"`
	MvmRunningNum int64 `json:"mvm_running_num,omitempty"`
	NicQueues     int64 `json:"nic_queues,omitempty"`

	DataDiskMB    int64 `json:"data_disk_mb,omitempty"`
	StorageDiskMB int64 `json:"storage_disk_mb,omitempty"`
}

// DiskUsage carries statfs / cubecow snapshots of disk fill percentage for
// the data, storage and system filesystems on the cubelet host. Values are
// 0~100 (percentage). Omit any dimension that cannot be observed.
type DiskUsage struct {
	DataDiskUsagePer    float64 `json:"data_disk_usage_per,omitempty"`
	StorageDiskUsagePer float64 `json:"storage_disk_usage_per,omitempty"`
	SysDiskUsagePer     float64 `json:"sys_disk_usage_per,omitempty"`
}

// LoadMetrics carries the host's physical load as observed by the cubelet.
// It feeds the scheduler's physical-resource guards (memFilter / cpuFilter):
// CpuUtilPercent is 0~100 averaged over the window between consecutive
// heartbeats, and MemUsageMB is MemTotal - MemAvailable so reclaimable page
// cache does not read as load. A nil Load section means "no fresh reading"
// (first sample, counter reset, or read failure) — never zero load.
type LoadMetrics struct {
	CpuUtilPercent float64 `json:"cpu_util_percent"`
	MemTotalMB     int64   `json:"mem_total_mb"`
	MemAvailableMB int64   `json:"mem_available_mb"`
	MemUsageMB     int64   `json:"mem_usage_mb"`
}

type Client struct {
	baseURLs   []string
	cursor     uint32
	httpClient *http.Client
}

type responseEnvelope struct {
	Ret *struct {
		RetCode int    `json:"ret_code"`
		RetMsg  string `json:"ret_msg"`
	} `json:"ret,omitempty"`
}

// New constructs a master client. endpoint may be a single host:port, a full
// URL, or a comma-separated list of either. When multiple endpoints are
// provided the client tries them in round-robin order on each request and
// fails over to the next on connection errors, providing simple HA against
// multiple cubemaster replicas without external service discovery.
func New(endpoint string, timeout time.Duration) *Client {
	return &Client{
		baseURLs: parseEndpoints(endpoint),
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func parseEndpoints(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, strings.TrimRight(p, "/"))
	}
	return out
}

func (c *Client) Readyz(ctx context.Context) error {
	return c.get(ctx, "/internal/v1/node-agent/readyz")
}

func (c *Client) RegisterNode(ctx context.Context, req *RegisterNodeRequest) error {
	return c.post(ctx, "/internal/v1/node-agent/nodes/register", req)
}

func (c *Client) UpdateNodeStatus(ctx context.Context, nodeID string, req *UpdateNodeStatusRequest) error {
	return c.post(ctx, "/internal/v1/node-agent/nodes/"+nodeID+"/status", req)
}

func (c *Client) get(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodGet, path, nil)
}

func (c *Client) post(ctx context.Context, path string, payload interface{}) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, path, body)
}

// do walks the configured endpoints round-robin and falls over on transport
// errors. HTTP-level errors (>=300) are returned without failover because
// they indicate a reachable peer that explicitly rejected the request, which
// should bubble up to the caller for retry on the next heartbeat.
func (c *Client) do(ctx context.Context, method, path string, body []byte) error {
	if len(c.baseURLs) == 0 {
		return fmt.Errorf("masterclient: no endpoint configured")
	}
	start := int(atomic.AddUint32(&c.cursor, 1)-1) % len(c.baseURLs)
	var lastErr error
	for i := 0; i < len(c.baseURLs); i++ {
		base := c.baseURLs[(start+i)%len(c.baseURLs)]
		var reqBody io.Reader
		if body != nil {
			reqBody = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, reqBody)
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("request %s %s failed: %w", method, base+path, err)
			continue
		}
		func() {
			defer resp.Body.Close()
			if resp.StatusCode >= 300 {
				lastErr = fmt.Errorf("request %s failed: %s", path, resp.Status)
				return
			}
			lastErr = decodeRet(resp.Body)
		}()
		return lastErr
	}
	return lastErr
}

func decodeRet(body io.Reader) error {
	var envelope responseEnvelope
	if err := json.NewDecoder(body).Decode(&envelope); err != nil {
		return err
	}
	if envelope.Ret != nil && envelope.Ret.RetCode != 200 {
		return fmt.Errorf("request failed: %s", envelope.Ret.RetMsg)
	}
	return nil
}
