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
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/hotswap"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"k8s.io/apimachinery/pkg/api/resource"
)

// ReloadInterval is the fallback cadence for file checks and global policy
// reconciliation. File notifications still trigger immediate updates.
const ReloadInterval = 10 * time.Second

// Keep in sync with CubeOps maxCPUOvercommit / maxMemOvercommit (quota.go).
const (
	maxHostCPUOvercommitFactor = 20.0
	maxHostMemOvercommitFactor = 3.0
)

var (
	cfg atomic.Pointer[Config]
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

	DisableHostCgroup bool `yaml:"disable_host_cgroup"`

	// DisableRestartPolicy stops new liveness probes and restart loops.
	// In-flight loops exit at their next check. Default false (enabled).
	DisableRestartPolicy bool `yaml:"disable_restart_policy"`

	// DisableRecoverLivenessProbes skips reattaching probes after this
	// process starts. A sandbox that is already dead still restarts.
	DisableRecoverLivenessProbes bool `yaml:"disable_recover_liveness_probes"`

	// DefaultLivenessProbe injects GET :49983/health only when the sandbox
	// has envd and the user did not set a probe. Nil means disabled.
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

	// OperatorAllowOut is a node-local allowlist (IPv4 CIDRs and port-scoped
	// IPv4 targets "<ip>[/32]:<port>:tcp|udp" or "<ip>[/32]:icmp") merged into
	// each sandbox's allow_out_v3 (preserves L7 precedence and does not
	// override global_deny_out). Restart to load changes; existing sandbox
	// policies retain their grants until updated or reinstalled.
	OperatorAllowOut   []string `yaml:"operator_allow_out"`
	DefaultDNSServers  []string `yaml:"default_dns_servers"`
	DefaultDNSSearches []string `yaml:"default_dns_searches"`
	DefaultDNSOptions  []string `yaml:"default_dns_options"`
	// DNSLearnServerIPCheckEnabled requires DNS learning to see a matching
	// allow_out_v3 /56 row for the query's resolver. Missing key is false so
	// upgrades from older releases keep the previous learning path. Fresh
	// installs ship this as true in dynamicconf/conf.yaml.
	DNSLearnServerIPCheckEnabled bool `yaml:"dns_learn_server_ip_check_enabled"`
	// GlobalEgressPolicy configures the node-local global egress denylist
	// enforced by CubeVS eBPF map global_deny_out.
	GlobalEgressPolicy *GlobalEgressPolicyConf `yaml:"global_egress_policy"`
	ReconcileInterval  time.Duration           `yaml:"reconcile_interval"`

	DisableCubeBoxTemplateBaseFormatPoolOfNumberVer bool `yaml:"disable_cube_box_template_base_format_pool_of_number_ver"`
}

func Init(configPath string, useDefault bool) (*Config, error) {
	var data interface{}
	watcher, err := hotswap.NewWatcher(configPath, int(ReloadInterval/time.Second), &Config{})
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
	cfg.Store(newCfg)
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

// ValidateHostConfig validates the node-local host section shared by Cubelet
// startup and config staging.
func ValidateHostConfig(h *HostConf) error {
	if h == nil {
		return nil
	}
	if h.Quota.Mem != "" {
		if _, err := resource.ParseQuantity(h.Quota.Mem); err != nil {
			return fmt.Errorf("invalid host.quota.mem_limit: %w", err)
		}
	}
	if h.Quota.CreationConcurrentNum < 0 {
		return fmt.Errorf("invalid host.quota.creation_concurrent_num: must be >= 0")
	}
	if err := validateHostOvercommitFactor(
		"cpu_overcommit_factor", h.Quota.CpuOvercommitFactor, maxHostCPUOvercommitFactor,
	); err != nil {
		return err
	}
	if err := validateHostOvercommitFactor(
		"mem_overcommit_factor", h.Quota.MemOvercommitFactor, maxHostMemOvercommitFactor,
	); err != nil {
		return err
	}
	if h.GC.CodeExpirationTime != "" {
		t, err := time.ParseDuration(h.GC.CodeExpirationTime)
		if err != nil || t <= 0 {
			return fmt.Errorf("invalid host.gc.code_expiration_time")
		}
	}
	if h.GC.ImageExpirationTime != "" {
		t, err := time.ParseDuration(h.GC.ImageExpirationTime)
		if err != nil || t <= 0 {
			return fmt.Errorf("invalid host.gc.image_expiration_time")
		}
	}
	return nil
}

// ValidateCommonConfig validates the shared common section. List fields are
// normalized the same way preHandle normalizes them before Cubelet startup
// validation, so raw YAML can be validated independently.
func ValidateCommonConfig(c *CommonConf) error {
	if c == nil {
		return nil
	}
	for _, dns := range normalizeStringList(c.DefaultDNSServers) {
		if net.ParseIP(dns) == nil {
			return fmt.Errorf("invalid common.default_dns_servers entry: %q", dns)
		}
	}
	for _, search := range normalizeStringList(c.DefaultDNSSearches) {
		if !validDNSConfigToken(search) {
			return fmt.Errorf("invalid common.default_dns_searches entry: %q", search)
		}
	}
	for _, option := range normalizeStringList(c.DefaultDNSOptions) {
		if !validDNSConfigToken(option) {
			return fmt.Errorf("invalid common.default_dns_options entry: %q", option)
		}
	}
	if _, err := globalegress.NormalizeOperatorAllowOut(normalizeStringList(c.OperatorAllowOut)); err != nil {
		return fmt.Errorf("invalid common.operator_allow_out: %w", err)
	}
	if _, err := ResolveGlobalEgressPolicy(c.GlobalEgressPolicy); err != nil {
		return err
	}
	return nil
}

// ValidateConfig is the single validation entry point for Cubelet configuration.
func ValidateConfig(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	if err := ValidateHostConfig(cfg.HostConf); err != nil {
		return err
	}
	return ValidateCommonConfig(cfg.Common)
}

func validate(cfg *Config) error {
	return ValidateConfig(cfg)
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

	// Preserve the existing YAML convention of ignoring blank entries.
	allow, err := globalegress.NormalizeOperatorAllowOut(normalizeStringList(config.Common.OperatorAllowOut))
	if err != nil {
		return nil, fmt.Errorf("invalid common.operator_allow_out: %w", err)
	}
	config.Common.OperatorAllowOut = allow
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
	return cfg.Load()
}

//go:noinline
func GetCommon() *CommonConf {
	return GetConfig().Common
}

// GetDNSLearnServerIPCheckEnabled reports whether DNS learning on this node
// requires the query destination to match an allow_out_v3 /56 row. A missing
// config or key is false.
func GetDNSLearnServerIPCheckEnabled() bool {
	if c := GetConfig(); c != nil && c.Common != nil {
		return c.Common.DNSLearnServerIPCheckEnabled
	}
	return false
}

// DefaultLivenessProbeEnabled reports whether the implicit envd HTTP probe is
// enabled. It is off unless a cluster explicitly opts in.
func DefaultLivenessProbeEnabled() bool {
	c := GetConfig()
	if c == nil || c.Common == nil || c.Common.DefaultLivenessProbe == nil || c.Common.DefaultLivenessProbe.Enabled == nil {
		return false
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
	cfg := GetConfig()
	if cfg == nil || cfg.HostConf == nil {
		return defaultHostConf()
	}
	return cfg.HostConf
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
	raw, ok := data.(*Config)
	if !ok || raw == nil || raw.Common == nil {
		fmt.Printf("reload Config ignored: missing top-level common mapping\n")
		return
	}
	conf, err := preHandle(raw)
	if err != nil {
		fmt.Printf("preHandle Config:%v fail:%v\n", data, err)
		return
	}
	err = validate(conf)
	if err != nil {
		fmt.Printf("validate Config:%v fail:%v\n", data, err)
		return
	}
	cfg.Store(conf)
	fmt.Printf("cfg:%+v\n", utils.InterfaceToString(conf))
	notify(conf)
}

func notify(config *Config) {
	listenerMutex.RLock()
	snapshot := append([]Watcher(nil), listeners...)
	listenerMutex.RUnlock()
	for _, l := range snapshot {
		l.OnEvent(config)
	}
}

type Watcher interface {
	OnEvent(data *Config)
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
