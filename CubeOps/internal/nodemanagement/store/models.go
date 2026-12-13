// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"time"

	"gorm.io/gorm"
)

type NodeRegistration struct {
	gorm.Model
	NodeID              string `gorm:"column:node_id"`
	HostIP              string `gorm:"column:host_ip"`
	GRPCPort            int    `gorm:"column:grpc_port"`
	LabelsJSON          string `gorm:"column:labels_json"`
	CapacityJSON        string `gorm:"column:capacity_json"`
	AllocatableJSON     string `gorm:"column:allocatable_json"`
	InstanceType        string `gorm:"column:instance_type"`
	ClusterLabel        string `gorm:"column:cluster_label"`
	QuotaCPU            int64  `gorm:"column:quota_cpu"`
	QuotaMemMB          int64  `gorm:"column:quota_mem_mb"`
	CreateConcurrentNum int64  `gorm:"column:create_concurrent_num"`
	MaxMvmNum           int64  `gorm:"column:max_mvm_num"`
	// PausedReleaseRatio is the heartbeat-reported ratio; NULL = not reported.
	PausedReleaseRatio *float64 `gorm:"column:paused_release_ratio"`
	HostFactsJSON      string   `gorm:"column:host_facts_json"`
	// Redundant columns for QueryHostFactCandidates filtering
	CPUIDHash         string `gorm:"column:cpuid_hash"`
	HostKernelRelease string `gorm:"column:host_kernel_release"`
	// Physical machine capacity (from HostFacts) for the overcommit guards.
	CPUCount   int64 `gorm:"column:cpu_count"`
	MemTotalMB int64 `gorm:"column:mem_total_mb"`
	// Platform global egress policy status reported by Cubelet.
	GlobalEgressRevision   int64  `gorm:"column:global_egress_revision"`
	GlobalEgressDenyCount  int    `gorm:"column:global_egress_deny_count"`
	GlobalEgressAllowCount int    `gorm:"column:global_egress_allow_count"`
	GlobalEgressLastError  string `gorm:"column:global_egress_last_error"`
}

func (NodeRegistration) TableName() string {
	return "t_cube_node_registration"
}

type NodeStatus struct {
	gorm.Model
	NodeID                string `gorm:"column:node_id"`
	ConditionsJSON        string `gorm:"column:conditions_json"`
	ImagesJSON            string `gorm:"column:images_json"`
	LocalTemplatesJSON    string `gorm:"column:local_templates_json"`
	HeartbeatUnix         int64  `gorm:"column:heartbeat_unix"`
	HeartbeatReceivedUnix int64  `gorm:"column:heartbeat_received_unix"`
	Healthy               bool   `gorm:"column:healthy"`
}

func (NodeStatus) TableName() string {
	return "t_cube_node_status"
}

// HostInfo mirrors the legacy host registry (t_cube_host_info), read-only.
type HostInfo struct {
	ID                  uint   `gorm:"column:id"`
	InsID               string `gorm:"column:ins_id"`
	IP                  string `gorm:"column:ip"`
	Region              string `gorm:"column:region"`
	Zone                string `gorm:"column:zone"`
	UUID                string `gorm:"column:uuid"`
	InstanceType        string `gorm:"column:instance_type"`
	ClusterLabel        string `gorm:"column:cube_cluster_label"`
	OssClusterLabel     string `gorm:"column:oss_cluster_label"`
	HostStatus          string `gorm:"column:host_status"`
	QuotaCPU            int64  `gorm:"column:quota_cpu"`
	QuotaMemMB          int64  `gorm:"column:quota_mem_mb"`
	CpuTotal            int64  `gorm:"column:cpu_total"`
	MemMBTotal          int64  `gorm:"column:mem_mb_total"`
	DataDiskGB          int64  `gorm:"column:data_disk_gb"`
	SysDiskGB           int64  `gorm:"column:sys_disk_gb"`
	CreateConcurrentNum int64  `gorm:"column:create_concurrent_num"`
	MaxMvmNum           int64  `gorm:"column:max_mvm_num"`
}

func (HostInfo) TableName() string { return "t_cube_host_info" }

// HostTypeInfo mirrors the legacy instance_type→cpu_type mapping table.
type HostTypeInfo struct {
	ID           uint   `gorm:"column:id"`
	InstanceType string `gorm:"column:instance_type"`
	CPUType      string `gorm:"column:cpu_type"`
}

func (HostTypeInfo) TableName() string { return "t_cube_host_type" }

// SubHostInfo mirrors the legacy machine sub-info table (t_cube_sub_host_info).
type SubHostInfo struct {
	ID                 uint   `gorm:"column:id"`
	InsID              string `gorm:"column:ins_id"`
	HostIP             string `gorm:"column:host_ip"`
	DeviceClass        string `gorm:"column:device_class"`
	DeviceID           int64  `gorm:"column:device_id"`
	InstanceFamily     string `gorm:"column:instance_family"`
	DedicatedClusterID string `gorm:"column:dedicated_cluster_id"`
	VirtualNodeQuota   string `gorm:"column:virtual_node_quota"`
}

func (SubHostInfo) TableName() string { return "t_cube_sub_host_info" }

type NodeComponentVersion struct {
	ID           uint   `gorm:"primarykey"`
	NodeID       string `gorm:"column:node_id"`
	Component    string `gorm:"column:component"`
	Version      string `gorm:"column:version"`
	Commit       string `gorm:"column:commit"`
	BuildTime    string `gorm:"column:build_time"`
	Source       string `gorm:"column:source"`
	ReportedUnix int64  `gorm:"column:reported_unix"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (NodeComponentVersion) TableName() string {
	return "t_cube_node_component_version"
}

type NodeOperation struct {
	ID        uint      `gorm:"primarykey"`
	NodeID    string    `gorm:"column:node_id"`
	Type      string    `gorm:"column:type"`
	Operator  string    `gorm:"column:operator"`
	Detail    string    `gorm:"column:detail"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

func (NodeOperation) TableName() string {
	return "t_cube_node_operation"
}

// NodeQuotaSpec is the desired quota row; the scheduler does not read it.
type NodeQuotaSpec struct {
	gorm.Model
	NodeID                string `gorm:"column:node_id"`
	MCpuLimit             int64  `gorm:"column:mcpu_limit"`
	MemLimit              string `gorm:"column:mem_limit"`
	MvmLimit              int64  `gorm:"column:mvm_limit"`
	CreationConcurrentNum int64  `gorm:"column:creation_concurrent_num"`
	// PausedReleaseRatio: NULL = inherit the cluster default; a value is an explicit override.
	PausedReleaseRatio *float64 `gorm:"column:paused_resource_release_ratio"`
	Revision           int64    `gorm:"column:revision"`
	UpdatedBy          string   `gorm:"column:updated_by"`
	// NodeManaged: true = all fields authoritative, false = ratio only.
	NodeManaged bool `gorm:"column:node_managed"`
}

func (NodeQuotaSpec) TableName() string {
	return "t_cube_node_quota_spec"
}

// MachineType is one row of the operator-managed machine type catalog.
// Membership is not stored here; it lives on the node machine-type label.
type MachineType struct {
	ID          uint      `gorm:"primarykey"`
	Name        string    `gorm:"column:name"`
	DisplayName string    `gorm:"column:display_name"`
	Description string    `gorm:"column:description"`
	CreatedBy   string    `gorm:"column:created_by"`
	UpdatedBy   string    `gorm:"column:updated_by"`
	CreatedAt   time.Time `gorm:"column:created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

func (MachineType) TableName() string { return "t_cube_machine_type" }

// ClusterGlobalEgressPolicyScope is the singleton scope key.
const ClusterGlobalEgressPolicyScope = "cluster"

// ClusterGlobalEgressPolicy stores the authoritative cluster-wide platform
// global egress policy pulled by nodes via ops-agent.
type ClusterGlobalEgressPolicy struct {
	gorm.Model
	Scope               string `gorm:"column:scope"`
	Enabled             bool   `gorm:"column:enabled"`
	DenyOutJSON         string `gorm:"column:deny_out_json"`
	AllowOutJSON        string `gorm:"column:allow_out_json"`
	AutoAllowDefaultDNS bool   `gorm:"column:auto_allow_default_dns"`
	AutoDenyNodeLocal   bool   `gorm:"column:auto_deny_node_local"`
	Revision            int64  `gorm:"column:revision"`
	Source              string `gorm:"column:source"`
	UpdatedBy           string `gorm:"column:updated_by"`
}

func (ClusterGlobalEgressPolicy) TableName() string {
	return "t_cube_cluster_global_egress_policy"
}
