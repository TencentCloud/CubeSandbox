// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestGuestPCPContainerAnnotation(t *testing.T) {
	key := constants.CubeAnnotationVMKernelCmdlineAppend
	raw := `["sysctl.vm.percpu_pagelist_high_fraction=128"]`
	src := &types.Container{Annotations: map[string]string{key: raw}}
	dst := &cubebox.ContainerConfig{Annotations: map[string]string{}}
	assert.NoError(t, checkAndGetContainerAnnotation(dst, src, true))
	assert.Equal(t, raw, dst.Annotations[key])
	assert.Error(t, checkAndGetContainerAnnotation(dst, src, false))
	src.Annotations[key] = `["sysctl.vm.percpu_pagelist_high_fraction=0128"]`
	assert.Error(t, checkAndGetContainerAnnotation(dst, src, true))
}

func ensureSandboxTestConfig(t *testing.T) *config.Config {
	t.Helper()
	// Reset the breaker so an unconfigured-Redis read cannot leak into the next test.
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	if cfg := config.GetConfig(); cfg != nil {
		return cfg
	}
	mydir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd failed: %v", err)
	}
	cfgPath := filepath.Clean(filepath.Join(mydir, "../../../conf.yaml"))
	if err := os.Setenv("CUBE_MASTER_CONFIG_PATH", cfgPath); err != nil {
		t.Fatalf("set CUBE_MASTER_CONFIG_PATH failed: %v", err)
	}
	cfg, err := config.Init()
	if err != nil {
		t.Fatalf("config.Init failed: %v", err)
	}
	return cfg
}

func TestValidateEgressRuleMatch(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	intPtr := func(i int) *int { return &i }

	valid := []struct {
		name  string
		match *types.EgressRuleMatch
	}{
		{"nil match", nil},
		{"empty match", &types.EgressRuleMatch{}},
		{"scheme only", &types.EgressRuleMatch{Scheme: strPtr("https")}},
		{"scheme case variant", &types.EgressRuleMatch{Scheme: strPtr("HTTPS")}},
		{"scheme with spaces", &types.EgressRuleMatch{Scheme: strPtr(" http ")}},
		{"port with scheme", &types.EgressRuleMatch{Port: intPtr(8443), Scheme: strPtr("https")}},
		{"port boundary low", &types.EgressRuleMatch{Port: intPtr(1), Scheme: strPtr("http")}},
		{"port boundary high", &types.EgressRuleMatch{Port: intPtr(65535), Scheme: strPtr("https")}},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			assert.NoError(t, validateEgressRuleMatch(tt.match, 0))
		})
	}

	invalid := []struct {
		name    string
		match   *types.EgressRuleMatch
		wantErr string
	}{
		{"port without scheme", &types.EgressRuleMatch{Port: intPtr(8443)}, "requires match.scheme"},
		{"port zero", &types.EgressRuleMatch{Port: intPtr(0), Scheme: strPtr("http")}, "[1, 65535]"},
		{"port negative", &types.EgressRuleMatch{Port: intPtr(-1), Scheme: strPtr("http")}, "[1, 65535]"},
		{"port too large", &types.EgressRuleMatch{Port: intPtr(65536), Scheme: strPtr("http")}, "[1, 65535]"},
		{"scheme not http", &types.EgressRuleMatch{Scheme: strPtr("ftp")}, "must be 'http' or 'https'"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			err := validateEgressRuleMatch(tt.match, 0)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateMaskRequestHost(t *testing.T) {
	for _, value := range []string{
		"localhost",
		"localhost:3000",
		"localhost:${PORT}",
		"my-app.example.com:${PORT}",
		"127.0.0.1:3000",
		"[::1]:${PORT}",
	} {
		t.Run("valid_"+value, func(t *testing.T) {
			assert.NoError(t, validateMaskRequestHost(value))
		})
	}

	for _, value := range []string{
		"",
		" localhost",
		"localhost ",
		"https://example.com",
		"example.com/path",
		"example.com?x=1",
		"example.com#fragment",
		"user@example.com",
		"bad\r\nInjected: value",
		"example.com:",
		"example.com:0",
		"example.com:99999",
		"localhost:${OTHER}",
		"localhost:${PORT",
		"[::1",
		"::1",
		"[::1]]:3000",
		"[::1]:",
		"例子.测试",
	} {
		t.Run("invalid_"+value, func(t *testing.T) {
			assert.Error(t, validateMaskRequestHost(value))
		})
	}
}

func Test_checkAndGetHostDirVolumeSource(t *testing.T) {
	type args struct {
		src *types.HostDirVolumeSources
		out *cubebox.Volume
	}
	tests := []struct {
		name      string
		args      args
		wantErr   bool
		wantPanic bool
	}{
		{
			name: "nil_src",
			args: args{
				src: nil,
				out: &cubebox.Volume{VolumeSource: &cubebox.VolumeSource{}},
			},
			wantErr: false,
		},
		{
			name: "empty_volume_sources",
			args: args{
				src: &types.HostDirVolumeSources{},
				out: &cubebox.Volume{VolumeSource: &cubebox.VolumeSource{}},
			},
			wantErr: false,
		},
		{
			name: "missing_name",
			args: args{
				src: &types.HostDirVolumeSources{
					VolumeSources: []*types.HostDirSource{
						{Name: "", HostPath: "/data/foo"},
					},
				},
				out: &cubebox.Volume{VolumeSource: &cubebox.VolumeSource{}},
			},
			wantErr: true,
		},
		{
			name: "missing_host_path",
			args: args{
				src: &types.HostDirVolumeSources{
					VolumeSources: []*types.HostDirSource{
						{Name: "vol1", HostPath: ""},
					},
				},
				out: &cubebox.Volume{VolumeSource: &cubebox.VolumeSource{}},
			},
			wantErr: true,
		},
		{
			name: "host_path_not_absolute",
			args: args{
				src: &types.HostDirVolumeSources{
					VolumeSources: []*types.HostDirSource{
						{Name: "vol1", HostPath: "relative/path"},
					},
				},
				out: &cubebox.Volume{VolumeSource: &cubebox.VolumeSource{}},
			},
			wantErr: true,
		},
		{
			name: "valid_single_source",
			args: args{
				src: &types.HostDirVolumeSources{
					VolumeSources: []*types.HostDirSource{
						{Name: "vol1", HostPath: "/data/shared"},
					},
				},
				out: &cubebox.Volume{VolumeSource: &cubebox.VolumeSource{}},
			},
			wantErr: false,
		},
		{
			name: "out_volumeSource_nil_panics",
			args: args{
				src: &types.HostDirVolumeSources{},
				out: &cubebox.Volume{},
			},
			wantPanic: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enableHostMountForTest(t)
			if tt.wantPanic {
				assert.Panics(t, func() {
					_ = checkAndGetHostDirVolumeSource(tt.args.src, tt.args.out)
				})
				return
			}
			err := checkAndGetHostDirVolumeSource(tt.args.src, tt.args.out)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkAndGetHostDirVolumeSource() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && tt.args.src != nil {
				assert.NotNil(t, tt.args.out.VolumeSource.HostDirVolumes)
				assert.Equal(t, len(tt.args.src.VolumeSources), len(tt.args.out.VolumeSource.HostDirVolumes.VolumeSources))
				if tt.name == "valid_single_source" {
					assert.Equal(t, "/data/shared", tt.args.out.VolumeSource.HostDirVolumes.VolumeSources[0].AllowedRoot)
				}
			}
		})
	}
}

func TestGetReqResourceRejectsCPUOverflowWhenMemIsValid(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	origScheduler := cfg.Scheduler
	cfg.Scheduler = &config.WrapperSchedulerConf{
		SchedulerConf: config.SchedulerConf{
			MaxMvmCPU:    "1",
			MaxMvmMemory: "8Gi",
		},
	}
	defer func() {
		cfg.Scheduler = origScheduler
	}()

	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{
			Name: "ctr-1",
			Resources: &types.Resource{
				Cpu: "2",
				Mem: "1Gi",
			},
		}},
	}

	_, _, err := getReqResource(req)
	if err == nil {
		t.Fatal("expected cpu overflow to return error")
	}
	if !strings.Contains(err.Error(), "cpu") {
		t.Fatalf("expected cpu validation error, got %v", err)
	}
}

func TestGetReqResourceRejectsCPUOverflowBeforeMemOverflow(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	origScheduler := cfg.Scheduler
	cfg.Scheduler = &config.WrapperSchedulerConf{
		SchedulerConf: config.SchedulerConf{
			MaxMvmCPU:    "1",
			MaxMvmMemory: "8Gi",
		},
	}
	defer func() {
		cfg.Scheduler = origScheduler
	}()

	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{
			Name: "ctr-1",
			Resources: &types.Resource{
				Cpu: "2",
				Mem: "9Gi",
			},
		}},
	}

	_, _, err := getReqResource(req)
	if err == nil {
		t.Fatal("expected cpu and mem overflow to return error")
	}
	if !strings.Contains(err.Error(), "cpu") {
		t.Fatalf("expected cpu validation error to win, got %v", err)
	}
}

func TestCheckAndGetAnnotationStripsPlatformPauseKeys(t *testing.T) {
	ensureSandboxTestConfig(t)
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationPauseSnapshotID:                  "snap-forged-pause",
			constants.CubeAnnotationLaunchMemorySnapshotID:           "tpl-forged",
			constants.CubeAnnotationRuntimeRestoreSnapshotID:         "snap-forged-restore",
			constants.CubeAnnotationRuntimeRestoreSnapshotAttachedAt: "2026-09-04T00:00:00Z",
			constants.CubeAnnotationRuntimeSnapshotID:                "snap-user-runtime",
		},
	}
	out := &cubebox.RunCubeSandboxRequest{}
	if err := checkAndGetAnnotation(req, out); err != nil {
		t.Fatalf("checkAndGetAnnotation: %v", err)
	}
	if _, ok := out.Annotations[constants.CubeAnnotationPauseSnapshotID]; ok {
		t.Fatal("user pause snapshot id must not be forwarded")
	}
	if _, ok := out.Annotations[constants.CubeAnnotationLaunchMemorySnapshotID]; ok {
		t.Fatal("user launch ancestor must not be forwarded")
	}
	if _, ok := out.Annotations[constants.CubeAnnotationRuntimeRestoreSnapshotID]; ok {
		t.Fatal("user restore-base must not be forwarded")
	}
	if got := out.Annotations[constants.CubeAnnotationRuntimeSnapshotID]; got != "snap-user-runtime" {
		t.Fatalf("other cube.master keys still forward, got %q", got)
	}
}

func TestStripUserCubeMasterLabelsDropsPauseKeys(t *testing.T) {
	got := stripUserCubeMasterLabels(map[string]string{
		constants.CubeAnnotationRuntimeRestoreSnapshotGen:        "42",
		constants.CubeAnnotationPauseSnapshotID:                  "snap-forged-pause",
		constants.CubeAnnotationLaunchMemorySnapshotID:           "tpl-forged",
		constants.CubeAnnotationRuntimeRestoreSnapshotID:         "snap-forged-restore",
		constants.CubeAnnotationRuntimeRestoreSnapshotAttachedAt: "2026-09-04T00:00:00Z",
		"user.label": "keep-me",
	})
	if _, ok := got[constants.CubeAnnotationPauseSnapshotID]; ok {
		t.Fatal("forged pause snapshot id must not reach Cubelet Labels")
	}
	if _, ok := got[constants.CubeAnnotationLaunchMemorySnapshotID]; ok {
		t.Fatal("forged launch ancestor must not reach Cubelet Labels")
	}
	if _, ok := got[constants.CubeAnnotationRuntimeRestoreSnapshotID]; ok {
		t.Fatal("forged restore-base must not reach Cubelet Labels")
	}
	if _, ok := got[constants.CubeAnnotationRuntimeRestoreSnapshotGen]; ok {
		t.Fatal("forged restore generation must not reach Cubelet Labels")
	}
	if _, ok := got[constants.CubeAnnotationRuntimeRestoreSnapshotAttachedAt]; ok {
		t.Fatal("forged restore-base timestamp must not reach Cubelet Labels")
	}
	if got["user.label"] != "keep-me" {
		t.Fatalf("ordinary labels must pass through, got %#v", got)
	}
	if stripUserCubeMasterLabels(nil) != nil {
		t.Fatal("nil labels stay nil")
	}
}

func TestConstructCubeletReqStripsForgedPauseLabels(t *testing.T) {
	ensureSandboxTestConfig(t)
	req := &types.CreateCubeSandboxReq{
		Request: &types.Request{RequestID: "req-label-strip"},
		Containers: []*types.Container{{
			Name: "ctr-1",
			Resources: &types.Resource{
				Cpu: "1",
				Mem: "1Gi",
			},
			Image: &types.ImageSpec{
				Image: "busybox:latest",
			},
		}},
		Annotations: map[string]string{
			constants.CubeAnnotationPauseSnapshotID:          "snap-anno-forged",
			constants.CubeAnnotationRuntimeRestoreSnapshotID: "snap-anno-restore",
		},
		Labels: map[string]string{
			constants.CubeAnnotationPauseSnapshotID:          "snap-label-forged",
			constants.CubeAnnotationRuntimeRestoreSnapshotID: "snap-label-restore",
			"app": "ok",
		},
	}
	out, err := ConstructCubeletReq(context.Background(), req)
	if err != nil {
		t.Fatalf("ConstructCubeletReq: %v", err)
	}
	if _, ok := out.Labels[constants.CubeAnnotationPauseSnapshotID]; ok {
		t.Fatal("user Label pause snapshot id must not be forwarded")
	}
	if _, ok := out.Labels[constants.CubeAnnotationRuntimeRestoreSnapshotID]; ok {
		t.Fatal("user Label restore-base must not be forwarded")
	}
	if out.Labels["app"] != "ok" {
		t.Fatalf("ordinary labels must pass through, got %#v", out.Labels)
	}
	if _, ok := out.Annotations[constants.CubeAnnotationPauseSnapshotID]; ok {
		t.Fatal("user annotation pause snapshot id must not be re-added after strip")
	}
	if _, ok := out.Annotations[constants.CubeAnnotationRuntimeRestoreSnapshotID]; ok {
		t.Fatal("user annotation restore-base must not be re-added after strip")
	}
}

func TestCheckAndGetAnnotationPreservesTemplateBlockQos(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	origExtraConf := cfg.ExtraConf
	cfg.ExtraConf = &config.ExtraConf{
		BlkQos: `{"bandwidth":{"size":1048576,"refill_time":1000}}`,
		FsQos:  `{}`,
	}
	t.Cleanup(func() { cfg.ExtraConf = origExtraConf })

	templateBlockQos := `{"bandwidth":{"size":67108864,"refill_time":1000},"ops":{"size":1000,"refill_time":1000}}`
	req := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		constants.CubeAnnotationsBlkQos: templateBlockQos,
	}}
	out := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{}}

	if err := checkAndGetAnnotation(req, out); err != nil {
		t.Fatalf("checkAndGetAnnotation error=%v", err)
	}
	if got := out.Annotations[constants.CubeAnnotationsBlkQos]; got != templateBlockQos {
		t.Fatalf("block qos annotation=%q, want template value %q", got, templateBlockQos)
	}
}

func TestCheckAndGetAnnotationUsesLegacyBlockQosWhenTemplateOmitsIt(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	origExtraConf := cfg.ExtraConf
	legacyBlockQos := `{"ops":{"size":500,"refill_time":1000}}`
	cfg.ExtraConf = &config.ExtraConf{
		BlkQos: legacyBlockQos,
		FsQos:  `{}`,
	}
	t.Cleanup(func() { cfg.ExtraConf = origExtraConf })

	req := &types.CreateCubeSandboxReq{Annotations: map[string]string{}}
	out := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{}}

	if err := checkAndGetAnnotation(req, out); err != nil {
		t.Fatalf("checkAndGetAnnotation error=%v", err)
	}
	if got := out.Annotations[constants.CubeAnnotationsBlkQos]; got != legacyBlockQos {
		t.Fatalf("block qos annotation=%q, want legacy value %q", got, legacyBlockQos)
	}
}
