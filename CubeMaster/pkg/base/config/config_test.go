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

func TestPreComHandleConfMaxProcs(t *testing.T) {
	// max_procs is a ceiling, not a requirement: 0 must survive the defaults
	// pass untouched so the Go runtime keeps whatever it computed at startup
	// (nproc, or the cgroup CPU quota on Go 1.25+).
	cfg := &Config{Common: &CommonConf{}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 0, cfg.Common.MaxProcs)

	cfg = &Config{Common: &CommonConf{MaxProcs: 32}}
	require.NoError(t, preComHandleConf(cfg))
	assert.Equal(t, 32, cfg.Common.MaxProcs)

	// Negative is a configuration error, not a silent fallback to the default:
	// it would otherwise read like a deliberate value while doing nothing.
	cfg = &Config{Common: &CommonConf{MaxProcs: -1}}
	err := preComHandleConf(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max_procs")
}

func TestPreHandlePropagatesMaxProcsError(t *testing.T) {
	// The startup path wraps preComHandleConf; a rejected max_procs must reach
	// the operator with the reason attached instead of a bare "preHandle fail".
	_, err := preHandle(&Config{Common: &CommonConf{MaxProcs: -1}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max_procs")
}

func TestApplyMaxProcsOnlyLowers(t *testing.T) {
	// The knob is a ceiling, not an override: on Go 1.25+ the runtime default
	// already reflects the cgroup CPU quota, so a value above the width in
	// effect must be ignored instead of over-subscribing the container.
	orig := runtime.GOMAXPROCS(0)
	narrowed := maxProcsApplied.Load()
	t.Cleanup(func() {
		runtime.GOMAXPROCS(orig)
		maxProcsApplied.Store(narrowed)
	})

	runtime.GOMAXPROCS(16)
	assert.Equal(t, 16, runtime.GOMAXPROCS(0))
	// The flag records whether max_procs is what set the width, so it must start
	// from a known state: what a previous test left behind says nothing here.
	maxProcsApplied.Store(false)

	if prev, now := (&Config{Common: &CommonConf{MaxProcs: 32}}).ApplyMaxProcs(); prev != 16 || now != 16 {
		t.Fatalf("max_procs above the current width must not raise it: prev=%d now=%d", prev, now)
	}
	assert.False(t, maxProcsApplied.Load(), "max_procs above the current width is inert and must not be recorded as applied")

	if prev, now := (&Config{Common: &CommonConf{MaxProcs: 4}}).ApplyMaxProcs(); prev != 16 || now != 4 {
		t.Fatalf("max_procs below the current width must lower it: prev=%d now=%d", prev, now)
	}
	assert.True(t, maxProcsApplied.Load(), "max_procs that lowered the width must be recorded as applied")
	// Both the reload path (value edited to 0) and a nil config must leave the
	// width alone rather than resetting it to something the runtime no longer
	// remembers.
	if prev, now := (&Config{Common: &CommonConf{}}).ApplyMaxProcs(); prev != 4 || now != 4 {
		t.Fatalf("unset max_procs must not touch the width: prev=%d now=%d", prev, now)
	}
	if prev, now := (*Config)(nil).ApplyMaxProcs(); prev != 4 || now != 4 {
		t.Fatalf("nil config must not touch the width: prev=%d now=%d", prev, now)
	}
}

func TestClassifyMaxProcsReload(t *testing.T) {
	// The switch in listener.OnEvent is the only place that mutates the
	// process-wide width at runtime, so the decision it takes is pinned here.
	cfgWith := func(n int) *Config { return &Config{Common: &CommonConf{MaxProcs: n}} }
	cases := []struct {
		name     string
		previous *Config
		conf     *Config
		prev     int
		now      int
		narrowed bool
		want     maxProcsReloadAction
	}{
		{"narrowed by the edit", cfgWith(32), cfgWith(8), 32, 8, true, maxProcsNarrowed},
		{"unchanged value and width", cfgWith(32), cfgWith(32), 32, 32, true, maxProcsUnchanged},
		{"raise attempted by the edit", cfgWith(32), cfgWith(64), 32, 32, true, maxProcsNotApplied},
		// A cap above the width in effect is a normal steady state (a bare-metal
		// value carried into a CPU-limited pod). Warning only when the edit
		// changed the value keeps unrelated reloads quiet.
		{"raise already in steady state", cfgWith(300), cfgWith(300), 256, 256, false, maxProcsUnchanged},
		// Lowering 32 -> 20 on a pod running at 16 is not a raise, so the message
		// must not claim one; the value simply still cannot be applied.
		{"lowered but still above the width", cfgWith(32), cfgWith(20), 16, 16, false, maxProcsNotApplied},
		{"key removed after narrowing", cfgWith(32), cfgWith(0), 32, 32, true, maxProcsLostNarrowing},
		// Removing a cap that never bound changes nothing, not even after a
		// restart, so there is nothing to warn about.
		{"key removed but never applied", cfgWith(32), cfgWith(0), 16, 16, false, maxProcsUnchanged},
		// The warning fires once, when the key is deleted. A later reload that
		// only touches an unrelated key must not repeat it: maxProcsApplied stays
		// set for the life of the process.
		{"key already absent on a later reload", cfgWith(0), cfgWith(0), 8, 8, true, maxProcsUnchanged},
		{"key never set", cfgWith(0), cfgWith(0), 256, 256, false, maxProcsUnchanged},
		{"no previous config", nil, cfgWith(64), 32, 32, false, maxProcsNotApplied},
		{"new config without common", cfgWith(32), &Config{}, 32, 32, true, maxProcsUnchanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyMaxProcsReload(tc.previous, tc.conf, tc.prev, tc.now, tc.narrowed)
			if got != tc.want {
				t.Fatalf("classify = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestApplyMaxProcsOnReload(t *testing.T) {
	// The reload path is the only place the width changes at runtime, so the
	// sequence is what matters: narrow once, stay quiet afterwards, warn once
	// when the key that did the narrowing is deleted.
	origWidth, origApplied := runtime.GOMAXPROCS(0), maxProcsApplied.Load()
	t.Cleanup(func() {
		runtime.GOMAXPROCS(origWidth)
		maxProcsApplied.Store(origApplied)
	})

	runtime.GOMAXPROCS(16)
	maxProcsApplied.Store(false)
	unset := &Config{Common: &CommonConf{}}
	capped := func(n int) *Config { return &Config{Common: &CommonConf{MaxProcs: n}} }

	if got := applyMaxProcsOnReload(unset, capped(8)); got != maxProcsNarrowed {
		t.Fatalf("a smaller max_procs on reload should narrow, got %d", got)
	}
	assert.Equal(t, 8, runtime.GOMAXPROCS(0))
	assert.True(t, maxProcsApplied.Load())

	// Staying at the same value, or editing an unrelated key, must not produce
	// a line: this is the steady state of every deployment that sets the key.
	if got := applyMaxProcsOnReload(capped(8), capped(8)); got != maxProcsUnchanged {
		t.Fatalf("an unchanged max_procs should be silent, got %d", got)
	}
	if got := applyMaxProcsOnReload(capped(8), &Config{Common: &CommonConf{MaxProcs: 8, HttpPort: 9001}}); got != maxProcsUnchanged {
		t.Fatalf("an unrelated edit should be silent, got %d", got)
	}

	// Deleting the key cannot restore the runtime default, so it warns once --
	// and only once: the flag stays set for the life of the process.
	if got := applyMaxProcsOnReload(capped(8), unset); got != maxProcsLostNarrowing {
		t.Fatalf("deleting a key that narrowed the process should warn, got %d", got)
	}
	if got := applyMaxProcsOnReload(unset, &Config{Common: &CommonConf{HttpPort: 9002}}); got != maxProcsUnchanged {
		t.Fatalf("a later unrelated edit after the removal should be silent, got %d", got)
	}
	assert.Equal(t, 8, runtime.GOMAXPROCS(0), "no reload path may widen the scheduler")
}

func TestListenerOnEventAppliesMaxProcs(t *testing.T) {
	// OnEvent is the reload entrypoint, so this asserts the width itself: with
	// the applyMaxProcsOnReload call removed from OnEvent, the classifier tests
	// would still pass but these assertions would not.
	origCfg, origWidth, origApplied := cfg, runtime.GOMAXPROCS(0), maxProcsApplied.Load()
	t.Cleanup(func() {
		cfg = origCfg
		runtime.GOMAXPROCS(origWidth)
		maxProcsApplied.Store(origApplied)
	})

	runtime.GOMAXPROCS(16)
	maxProcsApplied.Store(false)
	// preHandle fills in the rest of the config; validate only needs a log
	// section to be present.
	withLog := func(n int) *Config {
		return &Config{Common: &CommonConf{MaxProcs: n}, Log: &log.Conf{}}
	}

	cfg = withLog(0)
	narrowed := withLog(8)
	(&listener{}).OnEvent(narrowed)
	assert.Equal(t, 8, runtime.GOMAXPROCS(0), "a reload with a smaller max_procs must lower the width")
	assert.True(t, maxProcsApplied.Load())
	assert.Same(t, narrowed, cfg, "OnEvent must publish the reloaded config")

	(&listener{}).OnEvent(withLog(8))
	assert.Equal(t, 8, runtime.GOMAXPROCS(0), "an unrelated reload must leave the width alone")

	(&listener{}).OnEvent(withLog(0))
	assert.Equal(t, 8, runtime.GOMAXPROCS(0), "removing the key must not widen the width")
}

func TestCommonConfMaxProcsYAML(t *testing.T) {
	var cfg CommonConf
	require.NoError(t, yaml.Unmarshal([]byte("max_procs: 32\n"), &cfg))
	assert.Equal(t, 32, cfg.MaxProcs)

	var unset CommonConf
	require.NoError(t, yaml.Unmarshal([]byte("http_port: 8089\n"), &unset))
	assert.Equal(t, 0, unset.MaxProcs, "unset max_procs must stay 0 (= runtime default)")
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
