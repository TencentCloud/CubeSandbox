// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package config provides the configuration for the cube master
package config

import (
	"fmt"

	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestInit(t *testing.T) {
	mydir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	fmt.Printf("mydir=%s\n", mydir)
	if os.Getenv("CUBE_MASTER_CONFIG_PATH") == "" {
		configPath := filepath.Clean(filepath.Join(mydir, "../../../test/conf.yaml"))
		if _, statErr := os.Stat(configPath); os.IsNotExist(statErr) {
			t.Skipf("skip TestInit: config fixture not found: %s", configPath)
		}
		os.Setenv("CUBE_MASTER_CONFIG_PATH", configPath)
	}
	_, err = Init()
	assert.NoError(t, err)
	assert.Equal(t, 2, len(GetConfig().ExtraConf.BlkQosMap))
	assert.Equal(t, 2, len(GetConfig().ExtraConf.FsQosMap))

	assert.NotNil(t, GetConfig().Scheduler)
	assert.NotNil(t, GetConfig().Scheduler.LargeSizeAffinityConf)
	cubeboxConf := GetConfig().Scheduler.LargeSizeAffinityConf["cubebox"]
	assert.NotNil(t, cubeboxConf)
	assert.Equal(t, true, cubeboxConf.Enable)
	expectMem := resource.MustParse("100Gi")
	gotMem, err := resource.ParseQuantity(cubeboxConf.MemoryLowerWaterMark)
	assert.NoError(t, err)
	assert.True(t, expectMem.Equal(gotMem))
	expectCpu := resource.MustParse("100000m")
	gotCpu, err := resource.ParseQuantity(cubeboxConf.CpuLowerWaterMark)
	assert.NoError(t, err)
	assert.True(t, expectCpu.Equal(gotCpu))
}

func TestConfigLogsRedactCredentials(t *testing.T) {
	const configBody = `common: {http_port: 8089}
log: {level: info}
instance_db_config:
  addr: "127.0.0.1:3306"
  user: "cube"
  pwd: "db-secret-sentinel"
redis:
  nodes: "127.0.0.1:6379"
  password: "redis-secret-sentinel"
  sentinel_password: "sentinel-secret-sentinel"
auth:
  enable: true
  secret_key_map:
    alice:
      key: "signing-secret-sentinel"
cube_proxy_conf:
  admin_token: "proxy-secret-sentinel"
`
	secrets := []string{
		"db-secret-sentinel",
		"redis-secret-sentinel",
		"sentinel-secret-sentinel",
		"signing-secret-sentinel",
		"proxy-secret-sentinel",
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(configBody), 0o600))

	cmd := exec.Command(os.Args[0], "-test.run=^TestConfigRedactionProcessHelper$")
	cmd.Env = append(os.Environ(),
		"CONFIG_REDACTION_HELPER=startup",
		"CUBE_MASTER_CONFIG_PATH="+configPath,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	for _, secret := range secrets {
		require.NotContains(t, string(out), secret,
			"startup log exposed a configured credential: %s", out)
	}
	require.Contains(t, string(out), "[REDACTED]")
	require.Contains(t, string(out), "127.0.0.1:3306")
	require.Contains(t, string(out), "127.0.0.1:6379")
}

func TestConfigRedactionProcessHelper(t *testing.T) {
	mode := os.Getenv("CONFIG_REDACTION_HELPER")
	if mode == "" {
		return
	}

	conf, err := Init()
	require.NoError(t, err)
	require.Equal(t, "db-secret-sentinel", conf.InstanceDBConfig.Pwd)
	require.Equal(t, "redis-secret-sentinel", conf.RedisConf.Password)
	require.Equal(t, "sentinel-secret-sentinel", conf.RedisConf.SentinelPassword)
	require.Equal(t, "signing-secret-sentinel", conf.AuthConf.SecretKeyMap["alice"]["key"])
	require.Equal(t, "proxy-secret-sentinel", conf.CubeProxyConf.AdminToken)
}

func TestSandboxCacheTTLPreHandle(t *testing.T) {
	tests := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{name: "unset defaults to one minute", in: 0, want: time.Minute},
		{name: "explicit sixty seconds", in: 60 * time.Second, want: 60 * time.Second},
		{name: "negative disables", in: -1 * time.Second, want: -1 * time.Second},
		{name: "sub-second clamps to one second", in: time.Millisecond, want: time.Second},
		{name: "exactly one second stays", in: time.Second, want: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Common: &CommonConf{SandboxCacheTTL: tt.in}}
			assert.NoError(t, preComHandleConf(cfg))
			assert.Equal(t, tt.want, cfg.Common.SandboxCacheTTL)
		})
	}
}

func TestSandboxCacheTTLYAML(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want time.Duration
	}{
		{name: "sixty seconds", yaml: "common: {sandbox_cache_ttl: 60s}", want: 60 * time.Second},
		{name: "negative disables", yaml: "common: {sandbox_cache_ttl: -1s}", want: -1 * time.Second},
		{name: "one millisecond", yaml: "common: {sandbox_cache_ttl: 1ms}", want: time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c Config
			require.NoError(t, yaml.Unmarshal([]byte(tt.yaml), &c))
			require.NotNil(t, c.Common)
			assert.Equal(t, tt.want, c.Common.SandboxCacheTTL)
		})
	}
}

func TestSandboxCacheTTLHotReload(t *testing.T) {
	oldCfg := cfg
	oldListeners := listeners
	t.Cleanup(func() {
		cfg = oldCfg
		listeners = oldListeners
	})

	base := func(ttl time.Duration) *Config {
		return &Config{
			Common: &CommonConf{SandboxCacheTTL: ttl},
			Log:    &log.Conf{},
		}
	}

	(&listener{}).OnEvent(base(5 * time.Second))
	assert.Equal(t, 5*time.Second, GetConfig().Common.SandboxCacheTTL)

	// A zero value on reload re-applies the default.
	(&listener{}).OnEvent(base(0))
	assert.Equal(t, time.Minute, GetConfig().Common.SandboxCacheTTL)

	// A sub-second value on reload is clamped.
	(&listener{}).OnEvent(base(time.Millisecond))
	assert.Equal(t, time.Second, GetConfig().Common.SandboxCacheTTL)
}

func TestPreComHandleConfDistributionWorkersDefault(t *testing.T) {
	// Unset (or non-positive) distribution_workers falls back to the built-in
	// default of 4, matching the historical hardcoded defaultDistributionWorkers.
	cfg := &Config{Common: &CommonConf{}}
	assert.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 4, cfg.Common.DistributionWorkers)

	cfg = &Config{Common: &CommonConf{DistributionWorkers: -1}}
	assert.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 4, cfg.Common.DistributionWorkers)

	// An explicit positive value is preserved.
	cfg = &Config{Common: &CommonConf{DistributionWorkers: 16}}
	assert.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 16, cfg.Common.DistributionWorkers)
}

func TestPreComHandleConfTemplateCacheTTLDefault(t *testing.T) {
	cfg := &Config{Common: &CommonConf{}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, time.Minute, cfg.Common.TemplateCacheTTL)

	cfg = &Config{Common: &CommonConf{TemplateCacheTTL: 2 * time.Minute}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 2*time.Minute, cfg.Common.TemplateCacheTTL)

	cfg = &Config{Common: &CommonConf{TemplateCacheTTL: -time.Minute}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, time.Minute, cfg.Common.TemplateCacheTTL, "negative TTL falls back to default")

	cfg = &Config{Common: &CommonConf{TemplateCacheTTL: 100 * time.Millisecond}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, time.Second, cfg.Common.TemplateCacheTTL, "sub-second TTL is clamped to 1s")
}

func TestPreComHandleConfMaxProcs(t *testing.T) {
	cfg := &Config{Common: &CommonConf{}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 0, cfg.Common.MaxProcs)

	cfg = &Config{Common: &CommonConf{MaxProcs: 32}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 32, cfg.Common.MaxProcs)

	_, err := preHandle(&Config{Common: &CommonConf{MaxProcs: -1}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max_procs")
}

func TestApplyMaxProcsOnlyLowers(t *testing.T) {
	orig := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(orig) })

	runtime.GOMAXPROCS(16)
	prev, now := (&Config{Common: &CommonConf{MaxProcs: 32}}).ApplyMaxProcs()
	assert.Equal(t, 16, prev)
	assert.Equal(t, 16, now)

	prev, now = (&Config{Common: &CommonConf{MaxProcs: 4}}).ApplyMaxProcs()
	assert.Equal(t, 16, prev)
	assert.Equal(t, 4, now)

	prev, now = (&Config{Common: &CommonConf{}}).ApplyMaxProcs()
	assert.Equal(t, 4, prev)
	assert.Equal(t, 4, now)
}

func TestListenerOnEventAppliesMaxProcs(t *testing.T) {
	origCfg, origWidth := cfg, runtime.GOMAXPROCS(0)
	t.Cleanup(func() {
		cfg = origCfg
		runtime.GOMAXPROCS(origWidth)
	})

	runtime.GOMAXPROCS(16)
	withLog := func(n int) *Config {
		return &Config{Common: &CommonConf{MaxProcs: n}, Log: &log.Conf{}}
	}

	cfg = withLog(0)
	(&listener{}).OnEvent(withLog(8))
	assert.Equal(t, 8, runtime.GOMAXPROCS(0))

	(&listener{}).OnEvent(withLog(0))
	assert.Equal(t, 8, runtime.GOMAXPROCS(0))
}

func TestNestedLogSettingsUseSnakeCaseOnRoundTrip(t *testing.T) {
	var cfg Config
	err := yaml.Unmarshal([]byte("log:\n  file_size: 100\n  file_num: 10\n  enable_log_metric: true\n"), &cfg)
	assert.NoError(t, err)
	if !assert.NotNil(t, cfg.Log) {
		return
	}

	assert.Equal(t, 100, cfg.Log.FileSize)
	assert.Equal(t, 10, cfg.Log.FileNum)
	assert.True(t, cfg.Log.EnableLogMetric)

	encoded, err := yaml.Marshal(&cfg)
	assert.NoError(t, err)
	text := string(encoded)
	assert.Contains(t, text, "file_size: 100")
	assert.Contains(t, text, "file_num: 10")
	assert.Contains(t, text, "enable_log_metric: true")
	assert.NotContains(t, text, "fileSize:")
	assert.NotContains(t, text, "fileNum:")
	assert.NotContains(t, text, "enableLogMetric:")
}

func TestPreHandleCubeletConfAppSnapshotTimeout(t *testing.T) {
	tests := []struct {
		name string
		set  int
		want int
	}{
		{name: "unset", want: 300},
		{name: "negative", set: -1, want: 300},
		{name: "configured", set: 600, want: 600},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{CubeletConf: &CubeletConf{AppSnapshotTimeoutInSec: tt.set}}
			assert.NoError(t, preHandleCubeletConf(cfg))
			assert.Equal(t, tt.want, cfg.CubeletConf.AppSnapshotTimeoutInSec)
		})
	}
}

func TestGetEffectiveNodeMaxMemReservedInMBFallsBackForSmallNodes(t *testing.T) {
	sconf := &SchedulerConf{
		NodeMaxMemReservedInMB: 10 * 1024,
	}

	got := sconf.GetEffectiveNodeMaxMemReservedInMB("cubebox", 9450)
	assert.Equal(t, int64(945), got)
}

func TestGetEffectiveNodeMaxMemReservedInMBKeepsConfiguredValue(t *testing.T) {
	sconf := &SchedulerConf{
		NodeMaxMemReservedInMB: 512,
	}

	got := sconf.GetEffectiveNodeMaxMemReservedInMB("cubebox", 9450)
	assert.Equal(t, int64(512), got)
}

func TestPreHandleSchedulerIgnoreRedisAllocationDefault(t *testing.T) {
	cfg := &Config{Scheduler: &WrapperSchedulerConf{}}
	err := preHandleScheduler(cfg)
	assert.NoError(t, err)

	assert.NotNil(t, cfg.Scheduler.IgnoreRedisAllocation)
	assert.False(t, cfg.Scheduler.ShouldIgnoreRedisAllocation())
}

func TestHasDeprecatedOvercommitConfig(t *testing.T) {
	assert.False(t, (&SchedulerConf{}).hasDeprecatedOvercommitConfig())

	assert.True(t, (&SchedulerConf{
		DeprecatedOvercommitRatio: &deprecatedOvercommitRatioConf{CPURatio: 3, MemRatio: 2},
	}).hasDeprecatedOvercommitConfig())

	assert.True(t, (&SchedulerConf{
		DeprecatedOvercommitRatioByType: map[string]deprecatedOvercommitRatioConf{
			"cubebox_gpu": {CPURatio: 1, MemRatio: 1},
		},
	}).hasDeprecatedOvercommitConfig())

	var nilConf *SchedulerConf
	assert.False(t, nilConf.hasDeprecatedOvercommitConfig())
}

func TestEffectiveAllocated(t *testing.T) {
	ignore := false
	sconf := &SchedulerConf{IgnoreRedisAllocation: &ignore}
	assert.Equal(t, int64(1234), sconf.EffectiveAllocated(1234))

	defaultConf := &SchedulerConf{}
	assert.Equal(t, int64(1234), defaultConf.EffectiveAllocated(1234))

	ignoreTrue := true
	ignoring := &SchedulerConf{IgnoreRedisAllocation: &ignoreTrue}
	assert.Equal(t, int64(0), ignoring.EffectiveAllocated(1234))
}

func TestNodeAffinitySelectorAllowedKeySet(t *testing.T) {
	sconf := &SchedulerConf{
		NodeAffinitySelectorAllowedKeys: []string{"gpu"},
	}

	allowed := sconf.NodeAffinitySelectorAllowedKeySet()
	assert.Contains(t, allowed, constants.AffinityKeyZone)
	assert.Contains(t, allowed, constants.AffinityKeyClusterID)
	assert.Contains(t, allowed, constants.AffinityKeyMemorySize)
	assert.Contains(t, allowed, "gpu")
	assert.NotContains(t, allowed, constants.AffinityKeyDisaterRecoverGroup)
}

func TestNodeAffinitySelectorAllowedKeySet_NilReceiver(t *testing.T) {
	var sconf *SchedulerConf
	allowed := sconf.NodeAffinitySelectorAllowedKeySet()
	assert.Contains(t, allowed, constants.AffinityKeyZone)
	assert.Contains(t, allowed, constants.AffinityKeyClusterID)
	assert.Contains(t, allowed, constants.AffinityKeyInstanceType)
	assert.NotContains(t, allowed, "gpu")
}

func TestDefaultNodeAffinitySelectorAllowedKeySet(t *testing.T) {
	allowed := DefaultNodeAffinitySelectorAllowedKeySet()
	assert.Contains(t, allowed, constants.AffinityKeyZone)
	assert.Contains(t, allowed, constants.AffinityKeyClusterID)
	assert.Contains(t, allowed, constants.AffinityKeyCPUType)
	assert.Contains(t, allowed, constants.AffinityKeyMemorySize)
	assert.Contains(t, allowed, constants.AffinityKeyCPUCores)
	assert.Contains(t, allowed, constants.AffinityKeyInstanceType)
	assert.NotContains(t, allowed, "gpu")
	assert.NotContains(t, allowed, constants.AffinityKeyDisaterRecoverGroup)
}

func TestValidateAllowedHostMountPrefixes(t *testing.T) {
	tests := []struct {
		name     string
		prefixes []string
		wantErr  bool
	}{
		{"valid with trailing slash", []string{"/data/shared/"}, false},
		{"valid without trailing slash", []string{"/data/shared"}, false},
		{"multiple valid", []string{"/data/shared/", "/mnt/nfs/"}, false},
		{"reject root path /", []string{"/"}, true},
		{"reject root via traversal", []string{"/data/.."}, true},
		{"reject empty string", []string{""}, true},
		{"reject relative path", []string{"data/shared/"}, true},
		{"reject dot path", []string{"."}, true},
		{"one valid one invalid", []string{"/data/shared/", ""}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{
				Log: &log.Conf{},
				ExtraConf: &ExtraConf{
					AllowedHostMountPrefixes: tt.prefixes,
				},
			}
			err := validate(c)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestHostMountEnabled_DefaultOffAndExplicit(t *testing.T) {
	old := cfg
	defer func() { cfg = old }()

	cfg = nil
	assert.False(t, HostMountEnabled())

	// Missing extra_conf or unset key defaults to false.
	cfg = &Config{}
	assert.False(t, HostMountEnabled())

	cfg = &Config{ExtraConf: &ExtraConf{}}
	assert.False(t, HostMountEnabled())

	cfg = &Config{ExtraConf: &ExtraConf{EnableHostMount: false}}
	assert.False(t, HostMountEnabled())

	cfg = &Config{ExtraConf: &ExtraConf{EnableHostMount: true}}
	assert.True(t, HostMountEnabled())
}

func TestExtraConfEnableHostMountYAML(t *testing.T) {
	var disabled Config
	require.NoError(t, yaml.Unmarshal([]byte("extra_conf:\n  enable_host_mount: false\n"), &disabled))
	require.NotNil(t, disabled.ExtraConf)
	assert.False(t, disabled.ExtraConf.EnableHostMount)

	var enabled Config
	require.NoError(t, yaml.Unmarshal([]byte("extra_conf:\n  enable_host_mount: true\n"), &enabled))
	require.NotNil(t, enabled.ExtraConf)
	assert.True(t, enabled.ExtraConf.EnableHostMount)

	var nullVal Config
	require.NoError(t, yaml.Unmarshal([]byte("extra_conf:\n  enable_host_mount: null\n"), &nullVal))
	require.NotNil(t, nullVal.ExtraConf)
	assert.False(t, nullVal.ExtraConf.EnableHostMount)

	var legacy Config
	require.NoError(t, yaml.Unmarshal([]byte("common:\n  http_port: 8089\n"), &legacy))
	assert.Nil(t, legacy.ExtraConf)
}

func TestGetAllowedHostMountPrefixes_Default(t *testing.T) {
	old := cfg
	cfg = nil
	defer func() { cfg = old }()

	got := GetAllowedHostMountPrefixes()
	assert.Equal(t, []string{"/data/shared/"}, got)
}

func TestGetAllowedHostMountPrefixes_AutoAppendSlash(t *testing.T) {
	old := cfg
	cfg = &Config{
		ExtraConf: &ExtraConf{
			AllowedHostMountPrefixes: []string{"/data/shared", "/mnt/nfs/"},
		},
	}
	defer func() { cfg = old }()

	got := GetAllowedHostMountPrefixes()
	assert.Equal(t, []string{"/data/shared/", "/mnt/nfs/"}, got)
}

func TestGetAllowedHostMountPrefixes_DefensiveCopy(t *testing.T) {
	old := cfg
	cfg = &Config{
		ExtraConf: &ExtraConf{
			AllowedHostMountPrefixes: []string{"/data/shared/"},
		},
	}
	defer func() { cfg = old }()

	got := GetAllowedHostMountPrefixes()
	got[0] = "/hacked/"
	// original config must not be affected
	assert.Equal(t, "/data/shared/", cfg.ExtraConf.AllowedHostMountPrefixes[0])
}

func TestGetAllowedHostMountPrefixes_DefaultDefensiveCopy(t *testing.T) {
	old := cfg
	cfg = nil
	defer func() { cfg = old }()

	got := GetAllowedHostMountPrefixes()
	got[0] = "/hacked/"
	// package-level default must not be affected
	got2 := GetAllowedHostMountPrefixes()
	assert.Equal(t, "/data/shared/", got2[0])
}

func TestControlledProfileLabels(t *testing.T) {
	scheduler := &SchedulerConf{ProfileRouteLabelKeys: []string{"workload", "tenant"}}
	got := scheduler.ControlledProfileLabels(map[string]string{
		"workload": "burst",
		"tenant":   "team-a",
		"secret":   "must-not-leak",
	})
	assert.Equal(t, map[string]string{"workload": "burst", "tenant": "team-a"}, got)
}

func TestSchedulerProfileYAML(t *testing.T) {
	var parsed struct {
		Scheduler *WrapperSchedulerConf `yaml:"scheduler"`
	}
	err := yaml.Unmarshal([]byte(`
scheduler:
  profile_route_label_keys: [workload]
  profiles:
    - name: burst
      route:
        instance_types: ["S.*"]
        labels: {workload: burst}
      filters:
        - name: idle
          type: expr
          expr: node.creating < 8
      scores:
        - name: external
          type: grpc
          socket_path: /run/scheduler.sock
          timeout: 100ms
          weight: 2
      selection: {top_n: 5, method: spread}
      failure: {filter: fail-closed, score: default-score, no_candidate: fail}
`), &parsed)
	assert.NoError(t, err)
	if assert.NotNil(t, parsed.Scheduler) && assert.Len(t, parsed.Scheduler.Profiles, 1) {
		profile := parsed.Scheduler.Profiles[0]
		assert.Equal(t, "burst", profile.Name)
		assert.Equal(t, 100*time.Millisecond, profile.Scores[0].Timeout)
		assert.Equal(t, "spread", profile.Selection.Method)
	}
}

func TestPreHandleCubeletConfDefaultRestartPolicy(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "OnFailure"},
		{"OnFailure", "OnFailure"},
		{"never", "Never"},
		{"RESTART_POLICY_ALWAYS", "Always"},
	} {
		cfg := &Config{CubeletConf: &CubeletConf{DefaultRestartPolicy: tc.in}}
		if err := preHandleCubeletConf(cfg); err != nil {
			t.Fatalf("valid %q rejected: %v", tc.in, err)
		}
		if cfg.CubeletConf.DefaultRestartPolicy != tc.want {
			t.Fatalf("default_restart_policy %q normalized to %q, want %q", tc.in, cfg.CubeletConf.DefaultRestartPolicy, tc.want)
		}
	}
	cfg := &Config{CubeletConf: &CubeletConf{DefaultRestartPolicy: "Sometimes"}}
	if err := preHandleCubeletConf(cfg); err == nil {
		t.Fatal("expected invalid default_restart_policy to be rejected")
	}
}
