// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package config provides the configuration for the cubelet
package config

import (
	"fmt"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/hotswap"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Keep in sync with CubeOps maxCPUOvercommit / maxMemOvercommit (quota.go).
const (
	maxHostCPUOvercommitFactor = 20.0
	maxHostMemOvercommitFactor = 3.0
)

var (
	cfgMu sync.RWMutex
	cfg   *Config
)

type MetaServerConfig struct {
	MetaServerEndpoint  string `yaml:"meta_server_endpoint,omitempty"`
	NodeStatusMaxImages int32  `yaml:"node_status_max_images,omitempty"`
	// CubeMasterHTTPAddr is the CubeMaster HTTP address for artifact downloads.
	CubeMasterHTTPAddr string `yaml:"cubemaster_http_addr,omitempty"`
}

type Config struct {
	Common           *CommonConf       `yaml:"common"`
	Tenant           *TenantManager    `yaml:"tenant"`
	MetaServerConfig *MetaServerConfig `yaml:"meta_server_config"`
	HostConf         *HostConf         `yaml:"host"`
}

type HostConf struct {
	Quota          HostConfigQuota `yaml:"quota"`
	GC             HostConfigGC    `yaml:"gc"`
	SchedulerLabel string          `yaml:"scheduler_label"`
}

type HostConfigQuota struct {
	Cpu                   int    `yaml:"mcpu_limit"`
	Mem                   string `yaml:"mem_limit"`
	MvmLimit              int    `yaml:"mvm_limit"`
	CreationConcurrentNum int    `yaml:"creation_concurrent_num"`

	// CpuOvercommitFactor multiplies detected host CPU when mcpu_limit is unset
	// (or <= 0). Zero / omitted keeps the historical default of 2.0. Explicit
	// mcpu_limit always wins and ignores this factor. Must be finite and in
	// [0, 20]; 0 means "use default". The derived value is also what CubeOps
	// stores as node Capacity and CubeMaster uses for CPU watermark filters.
	CpuOvercommitFactor float64 `yaml:"cpu_overcommit_factor"`
	// MemOvercommitFactor multiplies detected host memory when mem_limit is
	// unset (or empty). Zero / omitted keeps the historical default of 1.25
	// (5/4). Explicit mem_limit always wins and ignores this factor. Must be
	// finite and in [0, 3]; 0 means "use default". Raising this also raises
	// the Capacity / MemMBTotal watermark CubeMaster uses for memfilter, so
	// the physical free-memory threshold scales with the same ratio.
	MemOvercommitFactor float64 `yaml:"mem_overcommit_factor"`

	// PausedResourceReleaseRatio is the paused-resource scheduling dial.
	// Pausing a sandbox snapshots it to disk and shuts the MicroVM down, so its
	// host CPU/RAM is already reclaimed; this ratio decides how much of that
	// quota is released back to the scheduler vs kept reserved as resume
	// headroom. It is in [0,1] (out-of-range values are clamped) and is applied
	// symmetrically to CPU and memory:
	//   0.0 (default) -- release nothing: paused sandboxes keep their full
	//                    quota, so resume is guaranteed. Identical to the legacy
	//                    behaviour (the safe zero-value default).
	//   1.0           -- release everything: maximum density, resume is purely
	//                    best-effort and rejected when the node can no longer
	//                    fit the sandbox (see admitAndReserve in the cubebox
	//                    service's Create path).
	//   0 < r < 1     -- release a fraction r and reserve (1-r) as headroom. A
	//                    pause-heavy node then (a) keeps room for its own
	//                    resumes and (b), because the reserved quota still shows
	//                    up in QuotaCpuUsage/QuotaMemUsage, is naturally
	//                    deprioritised by the cpu/mem quota scoring factors, so
	//                    the scheduler stops piling new sandboxes onto nodes
	//                    that already hold many paused ones.
	// This is a node-wide dial: it applies to every PAUSED/PAUSING sandbox
	// regardless of its storage backend. Resume admission runs against the
	// resolved host quota (the same fallback rules as node registration), so
	// a same-node resume can legitimately fail with a retriable 409 when the
	// released capacity has already been handed to another sandbox.
	// Disk is intentionally still counted (the pause snapshot occupies storage)
	// and paused sandboxes still count toward MvmNum, regardless of the ratio.
	PausedResourceReleaseRatio float64 `yaml:"paused_resource_release_ratio"`
}

type HostConfigGC struct {
	CodeExpirationTime  string `yaml:"code_expiration_time"`
	ImageExpirationTime string `yaml:"image_expiration_time"`
}

// DefaultLivenessProbeConf gates the envd health check used when a
// restarting sandbox has no user probe.
type DefaultLivenessProbeConf struct {
	Enabled *bool `yaml:"enabled"`
}

// SandboxStatusReportConf tunes the CubeMaster status client.
type SandboxStatusReportConf struct {
	Enabled   *bool         `yaml:"enabled"`
	Interval  time.Duration `yaml:"interval"`
	BatchSize int           `yaml:"batch_size"`
}

type CommonConf struct {
	CommonTimeout         time.Duration `yaml:"common_timeout"`
	LogLevel              string        `yaml:"log_level"`
	DescribeAsyncInterval time.Duration `yaml:"describe_asynchronous"`
	EnablePFMode          bool          `yaml:"enable_pf_mode"`
	DescribeBDFInterval   time.Duration `yaml:"describe_bdf"`
	DescribeBDFTimeout    time.Duration `yaml:"describe_bdf_timeout"`
	GetBDFByUuidCmd       string        `yaml:"get_bdf_by_uuid_cmd"`
	GetBDFByIfNameCmd     string        `yaml:"get_bdf_by_ifname_cmd"`
	CommandTimeout        time.Duration `yaml:"command_timeout"`

	DisableHostCgroup bool `yaml:"disable_host_cgroup"`

	// DisableRestartPolicy stops new liveness probes and restart loops.
	// In-flight loops exit at their next check. Default false (enabled).
	DisableRestartPolicy bool `yaml:"disable_restart_policy"`

	// DisableRecoverLivenessProbes skips reattaching probes after this
	// process starts. A sandbox that is already dead still restarts.
	DisableRecoverLivenessProbes bool `yaml:"disable_recover_liveness_probes"`

	// DefaultLivenessProbe injects GET :49983/health only when the sandbox
	// has envd and the user did not set a probe. Nil means enabled.
	DefaultLivenessProbe *DefaultLivenessProbeConf `yaml:"default_liveness_probe"`

	// SandboxStatusReport posts restart status to CubeMaster. Nil means
	// enabled, once a second, 100 items per batch.
	SandboxStatusReport *SandboxStatusReportConf `yaml:"sandbox_status_report"`

	DisableVmCgroup bool `yaml:"disable_vm_cgroup"`

	EnableSandboxExecCmdBeforeExist bool          `yaml:"enable_sandbox_exec_cmd_before_exist"`
	SandboxExecCmdTimeOut           time.Duration `yaml:"sandbox_exec_cmd_time_out"`
	SandboxExecCmdBeforeExist       []string      `yaml:"sandbox_exec_cmd_before_exist"`
	SandboxExecCmdBeforeExistLogOut bool          `yaml:"sandbox_exec_cmd_before_exist_log_out"`
	SandboxExecCmdOutMaxLines       int           `yaml:"sandbox_exec_cmd_out_max_lines"`
	SandboxExecCmdMatchLine         string        `yaml:"sandbox_exec_cmd_match_line"`
	SandboxExecCmdAfterMatch        []string      `yaml:"sandbox_exec_cmd_after_match"`
	SandboxExecCmdBase64AfterMatch  string        `yaml:"sandbox_exec_base64_cmd_after_match"`
	SandboxExecCmdAfterMatchLogOut  bool          `yaml:"sandbox_exec_cmd_after_match_log_out"`

	CgroupDisableMemoryReparentFile string `yaml:"cgroup_disable_memory_reparent_file"`
	CgroupDisableCpusetList         string `yaml:"cgroup_disable_cpuset_list"`

	DisableHostNetfile bool `yaml:"disable_host_netfile"`

	// OperatorAllowOut is an administrator-owned IPv4 CIDR or port-scoped
	// (<ipv4>[/32]:<port>:tcp|udp, <ipv4>[/32]:icmp) allowlist layered onto
	// every sandbox and folded into global_allow_out. Restart Cubelet after changes.
	OperatorAllowOut   []string                `yaml:"operator_allow_out"`
	GlobalEgressPolicy *GlobalEgressPolicyConf `yaml:"global_egress_policy,omitempty"`
	DefaultDNSServers  []string                `yaml:"default_dns_servers"`
	DefaultDNSSearches []string                `yaml:"default_dns_searches"`
	DefaultDNSOptions  []string                `yaml:"default_dns_options"`
	ReconcileInterval  time.Duration           `yaml:"reconcile_interval"`

	DisableCubeBoxTemplateBaseFormatPoolOfNumberVer bool `yaml:"disable_cube_box_template_base_format_pool_of_number_ver"`
}

func Init(configPath string, useDefault bool) (*Config, error) {
	var data interface{}
	watcher, err := hotswap.NewWatcher(configPath, 10, &Config{})
	if err != nil {
		return nil, err
	}
	watcher.AppendWatcher(&listener{})
	data, err = watcher.Init()
	if err != nil {

		if os.IsNotExist(err) && useDefault {
			fmt.Printf("%s\n", fmt.Errorf("[warn]config file not exist:%w", err))
			data = &Config{}
		} else {
			return nil, err
		}
	}
	newCfg, err := preHandle(data.(*Config))
	if err != nil {
		return nil, fmt.Errorf("preHandle config fail:%v", err)
	}
	err = validate(newCfg)
	if err != nil {
		return nil, fmt.Errorf("validate config fail:%v", err)
	}
	cfgMu.Lock()
	cfg = newCfg
	cfgMu.Unlock()
	fmt.Printf("cfg:%+v\n", utils.InterfaceToString(newCfg))
	return newCfg, nil
}

// validateHostOvercommitFactor accepts 0 ("use default") and rejects NaN/Inf,
// negatives, and values above the CubeOps overcommit ceiling.
func validateHostOvercommitFactor(name string, f, max float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > max {
		return fmt.Errorf("invalid host.quota.%s: must be finite and in [0, %g] (0 = use default)", name, max)
	}
	return nil
}

func validate(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	if cfg.HostConf != nil {
		if cfg.HostConf.Quota.Mem != "" {
			if _, err := resource.ParseQuantity(cfg.HostConf.Quota.Mem); err != nil {
				return fmt.Errorf("invalid host.quota.mem_limit: %w", err)
			}
		}
		if cfg.HostConf.Quota.CreationConcurrentNum < 0 {
			return fmt.Errorf("invalid host.quota.creation_concurrent_num: must be >= 0")
		}
		if err := validateHostOvercommitFactor(
			"cpu_overcommit_factor", cfg.HostConf.Quota.CpuOvercommitFactor, maxHostCPUOvercommitFactor,
		); err != nil {
			return err
		}
		if err := validateHostOvercommitFactor(
			"mem_overcommit_factor", cfg.HostConf.Quota.MemOvercommitFactor, maxHostMemOvercommitFactor,
		); err != nil {
			return err
		}
		if cfg.HostConf.GC.CodeExpirationTime != "" {
			t, err := time.ParseDuration(cfg.HostConf.GC.CodeExpirationTime)
			if err != nil || t <= 0 {
				return fmt.Errorf("invalid host.gc.code_expiration_time")
			}
		}
		if cfg.HostConf.GC.ImageExpirationTime != "" {
			t, err := time.ParseDuration(cfg.HostConf.GC.ImageExpirationTime)
			if err != nil || t <= 0 {
				return fmt.Errorf("invalid host.gc.image_expiration_time")
			}
		}
	}
	if cfg.Common != nil {
		for _, target := range cfg.Common.OperatorAllowOut {
			if _, err := cubevs.ValidateGlobalAllowTarget(target); err != nil {
				return fmt.Errorf("invalid common.operator_allow_out entry %q: %w", target, err)
			}
		}
		if err := validateGlobalEgressPolicy(cfg.Common.GlobalEgressPolicy); err != nil {
			return err
		}
		for _, dns := range cfg.Common.DefaultDNSServers {
			if net.ParseIP(dns) == nil {
				return fmt.Errorf("invalid common.default_dns_servers entry: %q", dns)
			}
		}
		// Guard combined expanded allowlist size against the kernel LPM map capacity.
		allowCap := len(cfg.Common.GlobalEgressPolicy.EffectiveAllowOut()) + len(cfg.Common.OperatorAllowOut)
		if cfg.Common.GlobalEgressPolicy.EffectiveAutoAllowDefaultDNS() {
			allowCap += 2 * len(cfg.Common.DefaultDNSServers)
		}
		if allowCap > cubevs.MaxGlobalPolicyEntries {
			return fmt.Errorf("combined global allow_out + operator_allow_out + default_dns_servers exceeds kernel map capacity (%d)", cubevs.MaxGlobalPolicyEntries)
		}
		for _, search := range cfg.Common.DefaultDNSSearches {
			if !validDNSConfigToken(search) {
				return fmt.Errorf("invalid common.default_dns_searches entry: %q", search)
			}
		}
		for _, option := range cfg.Common.DefaultDNSOptions {
			if !validDNSConfigToken(option) {
				return fmt.Errorf("invalid common.default_dns_options entry: %q", option)
			}
		}
	}
	return nil
}

// validDNSConfigToken mirrors netfile token rules for search/options config entries.
func validDNSConfigToken(item string) bool {
	for _, r := range item {
		if r <= ' ' || r == 0x7f || r == '#' || r == ';' {
			return false
		}
	}
	return true
}

func preHandle(config *Config) (*Config, error) {
	if config == nil {
		return nil, fmt.Errorf("config is nil")
	}
	if config.Common == nil {
		config.Common = &CommonConf{}
	}

	if config.HostConf == nil {
		config.HostConf = &HostConf{}
	}
	if config.HostConf.SchedulerLabel == "" {
		config.HostConf.SchedulerLabel = "default-cluster"
	}
	if config.HostConf.GC.CodeExpirationTime == "" {
		config.HostConf.GC.CodeExpirationTime = "72h"
	}
	if config.HostConf.GC.ImageExpirationTime == "" {
		config.HostConf.GC.ImageExpirationTime = "24h"
	}
	if config.Common.CommonTimeout == time.Duration(0) {
		config.Common.CommonTimeout = 10 * time.Second
	}
	if config.Common.DescribeAsyncInterval == time.Duration(0) {
		config.Common.DescribeAsyncInterval = 100 * time.Millisecond
	}

	if config.Common.SandboxExecCmdOutMaxLines == 0 {
		config.Common.SandboxExecCmdOutMaxLines = 2000
	}

	if config.Common.SandboxExecCmdTimeOut == time.Duration(0) {
		config.Common.SandboxExecCmdTimeOut = 1 * time.Second
	}

	if config.Common.DescribeBDFInterval == time.Duration(0) {

		config.Common.DescribeBDFInterval = 10 * time.Millisecond
	}
	if config.Common.DescribeBDFTimeout == time.Duration(0) {
		config.Common.DescribeBDFTimeout = 10 * time.Second
	}
	if config.Common.CommandTimeout == time.Duration(0) {
		config.Common.CommandTimeout = time.Second
	}

	if config.Common.GetBDFByUuidCmd == "" {
		config.Common.GetBDFByUuidCmd = "/usr/local/services/AdamPlugins-1.0/snhost_snic_sdk/cath/bm/tools/get_bdf_by_uuid"
	}

	if config.Common.GetBDFByIfNameCmd == "" {
		config.Common.GetBDFByIfNameCmd = "/usr/local/services/AdamPlugins-1.0/snhost_snic_sdk/cath/bm/tools/get_bdf_by_ifname"
	}
	config.Common.OperatorAllowOut = normalizeStringList(config.Common.OperatorAllowOut)
	normalizeGlobalEgressPolicy(config.Common.GlobalEgressPolicy)
	config.Common.DefaultDNSServers = normalizeStringList(config.Common.DefaultDNSServers)
	config.Common.DefaultDNSSearches = normalizeStringList(config.Common.DefaultDNSSearches)
	config.Common.DefaultDNSOptions = normalizeStringList(config.Common.DefaultDNSOptions)

	if config.Tenant == nil {
		config.Tenant = &TenantManager{
			Tenants:   make(map[string]*TenantConf),
			DefaultNS: namespaces.Default,
		}
	}
	if config.Tenant.DefaultNS == "" {
		config.Tenant.DefaultNS = namespaces.Default
	}
	for id, tenant := range config.Tenant.Tenants {
		if tenant.Namespace == "" {
			tenant.Namespace = id
		}
	}
	if config.Tenant.ZiyanUinListStr != "" {
		uniArr := strings.Split(config.Tenant.ZiyanUinListStr, ",")
		for _, uni := range uniArr {
			config.Tenant.Tenants[uni] = &TenantConf{
				Namespace: "ziyan",
			}
		}
	}

	if config.MetaServerConfig == nil {
		config.MetaServerConfig = &MetaServerConfig{}
	}
	if config.MetaServerConfig.MetaServerEndpoint == "" {
		config.MetaServerConfig.MetaServerEndpoint = "127.0.0.1:3010"
	}
	if config.MetaServerConfig.CubeMasterHTTPAddr == "" {
		config.MetaServerConfig.CubeMasterHTTPAddr = "127.0.0.1:8089"
	}
	if config.MetaServerConfig.NodeStatusMaxImages == 0 {
		config.MetaServerConfig.NodeStatusMaxImages = 40000
	}

	if config.Common.ReconcileInterval == 0 {
		config.Common.ReconcileInterval = time.Minute * 5
	}
	return config, nil
}

func normalizeStringList(values []string) []string {
	if len(values) == 0 {
		return values
	}
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		normalized = append(normalized, value)
	}
	return normalized
}

//go:noinline
func GetConfig() *Config {
	cfgMu.RLock()
	c := cfg
	cfgMu.RUnlock()
	return c
}

//go:noinline
func GetCommon() *CommonConf {
	return GetConfig().Common
}

// DefaultLivenessProbeEnabled is true unless config turns the envd probe off.
func DefaultLivenessProbeEnabled() bool {
	c := GetConfig()
	if c == nil || c.Common == nil || c.Common.DefaultLivenessProbe == nil || c.Common.DefaultLivenessProbe.Enabled == nil {
		return true
	}
	return *c.Common.DefaultLivenessProbe.Enabled
}

// RecoverLivenessProbesDisabled reports the debug switch that skips
// reattaching probes after process start.
func RecoverLivenessProbesDisabled() bool {
	c := GetConfig()
	if c == nil || c.Common == nil {
		return false
	}
	return c.Common.DisableRecoverLivenessProbes
}

// StatusReportEnabled is true unless sandbox_status_report.enabled is false.
func StatusReportEnabled() bool {
	c := GetConfig()
	if c == nil || c.Common == nil || c.Common.SandboxStatusReport == nil || c.Common.SandboxStatusReport.Enabled == nil {
		return true
	}
	return *c.Common.SandboxStatusReport.Enabled
}

// StatusReportInterval is the flush period. The default is one second.
func StatusReportInterval() time.Duration {
	c := GetConfig()
	if c == nil || c.Common == nil || c.Common.SandboxStatusReport == nil || c.Common.SandboxStatusReport.Interval <= 0 {
		return time.Second
	}
	return c.Common.SandboxStatusReport.Interval
}

// StatusReportBatchSize is how many sandboxes one POST carries. The default is 100.
func StatusReportBatchSize() int {
	c := GetConfig()
	if c == nil || c.Common == nil || c.Common.SandboxStatusReport == nil || c.Common.SandboxStatusReport.BatchSize <= 0 {
		return 100
	}
	return c.Common.SandboxStatusReport.BatchSize
}

func defaultHostConf() *HostConf {
	return &HostConf{
		SchedulerLabel: "default-cluster",
		GC: HostConfigGC{
			CodeExpirationTime:  "72h",
			ImageExpirationTime: "24h",
		},
	}
}

//go:noinline
func GetHostConf() *HostConf {
	c := GetConfig()
	if c == nil || c.HostConf == nil {
		return defaultHostConf()
	}
	return c.HostConf
}

//go:noinline
func GetPoolSizeForInit(defaultSize int) int {
	hostConf := GetHostConf()
	if hostConf != nil && hostConf.Quota.MvmLimit > 0 {
		return hostConf.Quota.MvmLimit
	}
	return defaultSize
}

type listener struct {
}

func (l *listener) OnEvent(data interface{}) {
	_ = l.OnEventResult(data)
}

// OnEventResult implements hotswap.RetryableListener so validation failures or
// failed watcher syncs keep backupOldCfg unchanged and retry on the next tick.
func (l *listener) OnEventResult(data interface{}) bool {
	conf, err := preHandle(data.(*Config))
	if err != nil {
		fmt.Printf("preHandle Config:%v fail:%v\n", data, err)
		RecordGlobalEgressError(fmt.Errorf("config preHandle failed: %w", err))
		return false
	}
	err = validate(conf)
	if err != nil {
		fmt.Printf("validate Config:%v fail:%v\n", data, err)
		RecordGlobalEgressError(fmt.Errorf("config validate failed: %w", err))
		return false
	}
	cfgMu.Lock()
	cfg = conf
	cfgMu.Unlock()
	fmt.Printf("cfg:%+v\n", utils.InterfaceToString(conf))
	return notify(conf)
}

func notify(config *Config) bool {
	listenerMutex.RLock()
	snapshot := append([]Watcher(nil), listeners...)
	listenerMutex.RUnlock()
	allOK := true
	for _, l := range snapshot {
		if rw, ok := l.(RetryableWatcher); ok {
			if !rw.OnEventResult(config) {
				allOK = false
			}
			continue
		}
		l.OnEvent(config)
	}
	return allOK
}

type Watcher interface {
	OnEvent(data *Config)
}

// RetryableWatcher is an optional extension of Watcher that reports whether
// the config update converged; returning false schedules a retry on the next
// hotswap sync tick.
type RetryableWatcher interface {
	Watcher
	OnEventResult(data *Config) bool
}

var listeners []Watcher
var listenerMutex sync.RWMutex

func AppendConfigWatcher(listener Watcher) {
	listenerMutex.Lock()
	defer listenerMutex.Unlock()
	listeners = append(listeners, listener)
}

type TenantManager struct {
	Tenants                map[string]*TenantConf `yaml:"tenants"`
	UseRespectiveNamespace bool                   `yaml:"useRespectiveNamespace"`
	DefaultNS              string                 `yaml:"defaultNS"`

	ZiyanUinListStr string `yaml:"ziyanUinListStr"`
}

type TenantConf struct {
	Namespace string `toml:"namespace"`
}

func GetTenantNamespaceFromMap(annos map[string]string) string {
	_ = annos
	return GetConfig().Tenant.DefaultNS
}
