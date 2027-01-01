// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func setHostMountEnabledForTest(t *testing.T, enabled bool) {
	t.Helper()
	cfg := ensureSandboxTestConfig(t)
	if cfg.ExtraConf == nil {
		cfg.ExtraConf = &config.ExtraConf{}
	}
	prev := cfg.ExtraConf.EnableHostMount
	cfg.ExtraConf.EnableHostMount = enabled
	t.Cleanup(func() {
		cfg.ExtraConf.EnableHostMount = prev
	})
}

func enableHostMountForTest(t *testing.T) {
	t.Helper()
	setHostMountEnabledForTest(t, true)
}

func TestInjectHostDirMounts_AllowedPrefix(t *testing.T) {
	tests := []struct {
		name    string
		opts    []HostDirMountOption
		wantErr bool
	}{
		{
			name: "valid path under /data/shared",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared/mydir", MountPath: "/mnt/data"},
			},
			wantErr: false,
		},
		{
			name: "valid nested path",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared/team/project/files", MountPath: "/workspace"},
			},
			wantErr: false,
		},
		{
			name: "rejected - root path",
			opts: []HostDirMountOption{
				{HostPath: "/", MountPath: "/mnt"},
			},
			wantErr: true,
		},
		{
			name: "rejected - /etc",
			opts: []HostDirMountOption{
				{HostPath: "/etc/passwd", MountPath: "/mnt/passwd"},
			},
			wantErr: true,
		},
		{
			name: "rejected - path traversal attempt",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared/../etc/shadow", MountPath: "/mnt/shadow"},
			},
			wantErr: true,
		},
		{
			name: "rejected - similar prefix but not under /data/shared/",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared_evil", MountPath: "/mnt"},
			},
			wantErr: true,
		},
		{
			name: "allowed - exact /data/shared directory",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared", MountPath: "/mnt"},
			},
			wantErr: false,
		},
		{
			name: "rejected - relative host path",
			opts: []HostDirMountOption{
				{HostPath: "data/shared/foo", MountPath: "/mnt"},
			},
			wantErr: true,
		},
		{
			name: "rejected - relative mount path",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared/foo", MountPath: "mnt"},
			},
			wantErr: true,
		},
		{
			name: "mixed valid and invalid entries",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared/ok", MountPath: "/mnt/ok"},
				{HostPath: "/etc/secret", MountPath: "/mnt/secret"},
			},
			wantErr: true,
		},
		{
			name: "path with redundant dots gets cleaned",
			opts: []HostDirMountOption{
				{HostPath: "/data/shared/foo/../bar", MountPath: "/mnt/bar"},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enableHostMountForTest(t)
			raw, err := json.Marshal(tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			req := &types.CreateCubeSandboxReq{
				Annotations: map[string]string{
					AnnotationHostDirMount: string(raw),
				},
			}
			err = injectHostDirMounts(context.Background(), req)
			if (err != nil) != tt.wantErr {
				t.Errorf("injectHostDirMounts() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestInjectHostDirMounts_MalformedJSON(t *testing.T) {
	enableHostMountForTest(t)
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `not valid json`,
		},
	}
	err := injectHostDirMounts(context.Background(), req)
	if err == nil {
		t.Error("expected error for malformed JSON annotation, got nil")
	}
}

func TestInjectHostDirMounts_Disabled(t *testing.T) {
	setHostMountEnabledForTest(t, false)

	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[{"hostPath":"/data/shared/data","mountPath":"/mnt/data"}]`,
		},
		Containers: []*types.Container{{Name: "work"}},
	}
	err := injectHostDirMounts(context.Background(), req)
	if err == nil {
		t.Fatal("expected error when host-mount is disabled")
	}
	if err.Error() != errHostMountDisabled.Error() {
		t.Fatalf("error=%q, want %q", err.Error(), errHostMountDisabled.Error())
	}
	if len(req.Volumes) != 0 {
		t.Fatalf("disabled host-mount must not inject volumes, got %d", len(req.Volumes))
	}
}

func TestInjectHostDirMounts_DisabledHostDirVolume(t *testing.T) {
	setHostMountEnabledForTest(t, false)
	req := &types.CreateCubeSandboxReq{
		Volumes: []*types.Volume{{
			VolumeSource: &types.VolumeSource{
				HostDirVolumeSources: &types.HostDirVolumeSources{
					VolumeSources: []*types.HostDirSource{
						{Name: "host-vol", HostPath: "/data/shared/data"},
					},
				},
			},
		}},
		Containers: []*types.Container{{Name: "work"}},
	}
	err := injectHostDirMounts(context.Background(), req)
	if err == nil {
		t.Fatal("expected error for host_dir volume when host-mount is disabled")
	}
	if err.Error() != errHostMountDisabled.Error() {
		t.Fatalf("error=%q, want %q", err.Error(), errHostMountDisabled.Error())
	}
}

func TestInjectHostDirMounts_DisabledEmptyListIsNoop(t *testing.T) {
	setHostMountEnabledForTest(t, false)

	for _, raw := range []string{"[]", "null", "NULL", " [] "} {
		t.Run(raw, func(t *testing.T) {
			req := &types.CreateCubeSandboxReq{
				Annotations: map[string]string{
					AnnotationHostDirMount: raw,
				},
				Containers: []*types.Container{{Name: "work"}},
			}
			if err := injectHostDirMounts(context.Background(), req); err != nil {
				t.Fatalf("empty host-mount %q must be a no-op when disabled, got %v", raw, err)
			}
			if len(req.Volumes) != 0 {
				t.Fatalf("empty host-mount must not inject volumes, got %d", len(req.Volumes))
			}
		})
	}
}

func TestInjectHostDirMounts_DisabledMalformedJSON(t *testing.T) {
	setHostMountEnabledForTest(t, false)

	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `not valid json`,
		},
	}
	err := injectHostDirMounts(context.Background(), req)
	if err == nil {
		t.Fatal("expected error for malformed JSON annotation when host-mount is disabled")
	}
	if err.Error() != errHostMountDisabled.Error() {
		t.Fatalf("error=%q, want %q", err.Error(), errHostMountDisabled.Error())
	}
}

func TestInjectPluginVolumeMounts_Readonly(t *testing.T) {
	tests := []struct {
		name         string
		volumeName   string
		annotation   string
		wantReadonly bool
	}{
		{
			name:         "readonly forwarded",
			volumeName:   "dataset-volume",
			annotation:   `[{"name":"dataset-volume","container_path":"/dataset","readonly":true}]`,
			wantReadonly: true,
		},
		{
			name:         "readonly omitted defaults to false",
			volumeName:   "workspace-volume",
			annotation:   `[{"name":"workspace-volume","container_path":"/workspace"}]`,
			wantReadonly: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &types.CreateCubeSandboxReq{
				Annotations: map[string]string{
					AnnotationPluginVolumeMounts: tt.annotation,
				},
				Volumes:    []*types.Volume{{Name: tt.volumeName}},
				Containers: []*types.Container{{Name: "main"}, {Name: "sidecar"}},
			}

			if err := injectPluginVolumeMounts(context.Background(), req); err != nil {
				t.Fatalf("injectPluginVolumeMounts() error = %v", err)
			}
			for _, container := range req.Containers {
				if got := len(container.VolumeMounts); got != 1 {
					t.Fatalf("container %q len(VolumeMounts) = %d, want 1", container.Name, got)
				}
				if got := container.VolumeMounts[0].Readonly; got != tt.wantReadonly {
					t.Errorf("container %q VolumeMounts[0].Readonly = %v, want %v", container.Name, got, tt.wantReadonly)
				}
			}
		})
	}
}

func TestInjectPluginVolumeMounts_InvalidReadonlyType(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationPluginVolumeMounts: `[{"name":"dataset","container_path":"/dataset","readonly":"true"}]`,
		},
		Containers: []*types.Container{{Name: "main"}},
	}

	if err := injectPluginVolumeMounts(context.Background(), req); err == nil {
		t.Fatal("injectPluginVolumeMounts() error = nil, want invalid readonly type error")
	}
}

func TestInjectPluginVolumeMountsIsIdempotentForSnapshotRestore(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationPluginVolumeMounts: `[{"name":"dataset","container_path":"/dataset","readonly":true}]`,
		},
		Volumes:    []*types.Volume{{Name: "dataset"}},
		Containers: []*types.Container{{Name: "main"}},
	}
	require.NoError(t, injectPluginVolumeMounts(context.Background(), req))
	require.NoError(t, injectPluginVolumeMounts(context.Background(), req))
	require.Len(t, req.Containers[0].VolumeMounts, 1)
	assert.Equal(t, "dataset", req.Containers[0].VolumeMounts[0].GetName())
	assert.True(t, req.Containers[0].VolumeMounts[0].GetReadonly())
}

func TestInjectPluginVolumeMountsRejectsConflictingStoredMount(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationPluginVolumeMounts: `[{"name":"dataset","container_path":"/dataset"}]`,
		},
		Volumes: []*types.Volume{{Name: "dataset"}},
		Containers: []*types.Container{{
			Name: "main",
			VolumeMounts: []*cubeboxv1.VolumeMounts{{
				Name:          "dataset",
				ContainerPath: "/other",
			}},
		}},
	}
	err := injectPluginVolumeMounts(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicts")
}

func TestPluginVolumeMountsEqual(t *testing.T) {
	base := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationPluginVolumeMounts: `[{"name":"data","container_path":"/data/vol","readonly":false}]`,
	}}
	same := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationPluginVolumeMounts: `[{"name":"data","container_path":"/data/vol"}]`,
	}}
	extra := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationPluginVolumeMounts: `[{"name":"data","container_path":"/data/vol"},{"name":"other","container_path":"/data/other"}]`,
	}}
	ok, err := PluginVolumeMountsEqual(base, same)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = PluginVolumeMountsEqual(nil, &types.CreateCubeSandboxReq{})
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = PluginVolumeMountsEqual(base, extra)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestValidateHostPath(t *testing.T) {
	tests := []struct {
		name            string
		path            string
		wantErr         bool
		wantPath        string
		wantAllowedRoot string
	}{
		{"under allowed prefix", "/data/shared/foo", false, "/data/shared/foo", "/data/shared"},
		{"exact allowed dir", "/data/shared", false, "/data/shared", "/data/shared"},
		{"traversal escape", "/data/shared/../secret", true, "", ""},
		{"unrelated path", "/tmp/data", true, "", ""},
		{"prefix spoof", "/data/shared_hack/x", true, "", ""},
		{"path with dots cleaned", "/data/shared/a/../b", false, "/data/shared/b", "/data/shared"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gotRoot, err := validateHostPath(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateHostPath(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.wantPath {
				t.Errorf("validateHostPath(%q) = %q, want %q", tt.path, got, tt.wantPath)
			}
			if !tt.wantErr && gotRoot != tt.wantAllowedRoot {
				t.Errorf("validateHostPath(%q) allowedRoot = %q, want %q", tt.path, gotRoot, tt.wantAllowedRoot)
			}
		})
	}
}

func TestValidateHostPathUsesBroadestMatchingPrefix(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	if cfg.ExtraConf == nil {
		cfg.ExtraConf = &config.ExtraConf{}
	}
	prev := cfg.ExtraConf.AllowedHostMountPrefixes
	t.Cleanup(func() { cfg.ExtraConf.AllowedHostMountPrefixes = prev })

	for _, prefixes := range [][]string{
		{"/data/shared/a", "/data/shared/", "/data/shared/a/b/", "/mnt/nfs/"},
		{"/data/shared/a/b/", "/mnt/nfs", "/data/shared/a/", "/data/shared"},
	} {
		cfg.ExtraConf.AllowedHostMountPrefixes = prefixes
		tests := []struct {
			path            string
			wantAllowedRoot string
		}{
			{"/data/shared/a", "/data/shared"},
			{"/data/shared/a/file", "/data/shared"},
			{"/data/shared/a/b", "/data/shared"},
			{"/data/shared/a/b/file", "/data/shared"},
			{"/data/shared/other", "/data/shared"},
			{"/mnt/nfs/x", "/mnt/nfs"},
		}
		for _, tt := range tests {
			got, allowedRoot, err := validateHostPath(tt.path)
			require.NoError(t, err, "prefixes=%v path=%s", prefixes, tt.path)
			require.Equal(t, tt.path, got)
			require.Equal(t, tt.wantAllowedRoot, allowedRoot, "prefixes=%v path=%s", prefixes, tt.path)
		}
	}
}

func TestInjectHostDirMountsSetsHostPathOnVolumeMount(t *testing.T) {
	enableHostMountForTest(t)
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[{"hostPath":"/data/shared/data","mountPath":"/mnt/data","readOnly":true}]`,
		},
		Containers: []*types.Container{{Name: "work"}},
	}

	if err := injectHostDirMounts(context.Background(), req); err != nil {
		t.Fatalf("injectHostDirMounts() error=%v", err)
	}
	if len(req.Containers[0].VolumeMounts) != 1 {
		t.Fatalf("volume mount count=%d want 1", len(req.Containers[0].VolumeMounts))
	}
	mount := req.Containers[0].VolumeMounts[0]
	if mount.GetHostPath() != "/data/shared/data" {
		t.Fatalf("HostPath=%q want /data/shared/data", mount.GetHostPath())
	}
	if mount.GetContainerPath() != "/mnt/data" || !mount.GetReadonly() {
		t.Fatalf("unexpected mount: %+v", mount)
	}
}

func TestInjectHostDirMountsIsIdempotentForSnapshotRestore(t *testing.T) {
	enableHostMountForTest(t)
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[
				{"hostPath":"/data/shared/rw","mountPath":"/mnt/rw"},
				{"hostPath":"/data/shared/ro","mountPath":"/mnt/ro","readOnly":true}
			]`,
		},
		Containers: []*types.Container{{Name: "work"}},
	}

	if err := injectHostDirMounts(context.Background(), req); err != nil {
		t.Fatalf("first injectHostDirMounts() error=%v", err)
	}
	if err := injectHostDirMounts(context.Background(), req); err != nil {
		t.Fatalf("second injectHostDirMounts() error=%v", err)
	}
	if len(req.Volumes) != 2 {
		t.Fatalf("volume count=%d want 2", len(req.Volumes))
	}
	if len(req.Containers[0].VolumeMounts) != 2 {
		t.Fatalf("volume mount count=%d want 2", len(req.Containers[0].VolumeMounts))
	}
}

func TestCreateRequestHasHostMount(t *testing.T) {
	t.Parallel()
	if createRequestHasHostMount(nil) {
		t.Fatal("nil spec must not pin")
	}
	if createRequestHasHostMount(&types.CreateCubeSandboxReq{}) {
		t.Fatal("empty spec must not pin")
	}
	if createRequestHasHostMount(&types.CreateCubeSandboxReq{
		Annotations: map[string]string{AnnotationHostDirMount: "[]"},
	}) {
		t.Fatal("empty host-mount list must not pin")
	}
	if !createRequestHasHostMount(&types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[{"hostPath":"/data/shared/a","mountPath":"/mnt"}]`,
		},
	}) {
		t.Fatal("host-mount annotation must pin")
	}
	if !createRequestHasHostMount(&types.CreateCubeSandboxReq{
		Annotations: map[string]string{AnnotationHostDirMount: `not-json`},
	}) {
		t.Fatal("malformed host-mount annotation must pin")
	}
	if !createRequestHasHostMount(&types.CreateCubeSandboxReq{
		Volumes: []*types.Volume{{
			VolumeSource: &types.VolumeSource{
				HostDirVolumeSources: &types.HostDirVolumeSources{
					VolumeSources: []*types.HostDirSource{{HostPath: "/data/shared/a"}},
				},
			},
		}},
	}) {
		t.Fatal("HostDir volume must pin")
	}
}

func TestWritablePluginVolumeMounts(t *testing.T) {
	req := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationPluginVolumeMounts: `[{"name":"ro","readonly":true},{"name":"rw"},{"name":"","readonly":false}]`,
	}}
	got, err := WritablePluginVolumeMounts(req)
	if err != nil {
		t.Fatalf("WritablePluginVolumeMounts: %v", err)
	}
	if len(got) != 1 || got[0] != "rw" {
		t.Fatalf("writable = %v, want [rw]", got)
	}
}

func TestWritablePluginVolumeMountsWithoutAnnotation(t *testing.T) {
	got, err := WritablePluginVolumeMounts(&types.CreateCubeSandboxReq{})
	if err != nil || got != nil {
		t.Fatalf("got %v, %v", got, err)
	}
}
