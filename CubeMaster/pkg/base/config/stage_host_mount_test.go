// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package config

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

const stagedHostMountConf = `extra_conf:
  enable_host_mount: false
  allowed_host_mount_prefixes:
    - "/data/shared/"
`

func decodeHostMountKey(t *testing.T, data []byte) (bool, bool) {
	t.Helper()
	var doc struct {
		ExtraConf struct {
			EnableHostMount *bool `yaml:"enable_host_mount"`
		} `yaml:"extra_conf"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("unmarshal staged: %v", err)
	}
	if doc.ExtraConf.EnableHostMount == nil {
		return false, false
	}
	return *doc.ExtraConf.EnableHostMount, true
}

func TestStageHostMountBytes(t *testing.T) {
	postSwitchBaseline := "extra_conf:\n  enable_host_mount: false\n"
	legacyBaseline := "common:\n  http_port: 8089\n"

	tests := []struct {
		name      string
		installed string
		baseline  string
		wantValue bool
		wantKey   bool
		wantErr   bool
	}{
		{
			name:      "explicit false with comment",
			installed: "extra_conf:\n  enable_host_mount: false  # keep host binds off\n",
			wantValue: false,
			wantKey:   true,
		},
		{
			name:      "explicit false uppercase",
			installed: "extra_conf:\n  enable_host_mount: False\n",
			wantValue: false,
			wantKey:   true,
		},
		{
			name:      "explicit true",
			installed: "extra_conf:\n  enable_host_mount: true\n",
			baseline:  postSwitchBaseline,
			wantValue: true,
			wantKey:   true,
		},
		{
			name:      "legacy missing key without baseline materializes explicit true",
			installed: "extra_conf:\n  allowed_host_mount_prefixes:\n    - \"/data/shared/\"\n",
			wantValue: true,
			wantKey:   true,
		},
		{
			name:      "legacy missing extra_conf without baseline materializes explicit true",
			installed: "common:\n  http_port: 8089\n",
			wantValue: true,
			wantKey:   true,
		},
		{
			name:      "legacy missing key with pre-switch baseline materializes explicit true",
			installed: "extra_conf:\n  allowed_host_mount_prefixes:\n    - \"/data/shared/\"\n",
			baseline:  legacyBaseline,
			wantValue: true,
			wantKey:   true,
		},
		{
			name:      "null extra_conf without baseline materializes explicit true",
			installed: "extra_conf: null\n",
			wantValue: true,
			wantKey:   true,
		},
		{
			name:      "post-switch omitted key stays false",
			installed: "extra_conf:\n  allowed_host_mount_prefixes:\n    - \"/data/shared/\"\n",
			baseline:  postSwitchBaseline,
			wantValue: false,
			wantKey:   true,
		},
		{
			name:      "post-switch omitted extra_conf stays false",
			installed: "common:\n  http_port: 8089\n",
			baseline:  postSwitchBaseline,
			wantValue: false,
			wantKey:   true,
		},
		{
			name:      "null value stays false even without baseline",
			installed: "extra_conf:\n  enable_host_mount: null\n",
			wantValue: false,
			wantKey:   true,
		},
		{
			name:      "empty value stays false",
			installed: "extra_conf:\n  enable_host_mount:\n",
			wantValue: false,
			wantKey:   true,
		},
		{
			name:      "quoted string is not a boolean",
			installed: "extra_conf:\n  enable_host_mount: \"false\"\n",
			wantErr:   true,
		},
		{
			name:      "malformed installed yaml",
			installed: "extra_conf: [unterminated\n",
			wantErr:   true,
		},
		{
			name:      "malformed baseline yaml",
			installed: "common:\n  http_port: 8089\n",
			baseline:  "extra_conf: [unterminated\n",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var baselineBytes []byte
			if tt.baseline != "" {
				baselineBytes = []byte(tt.baseline)
			}
			out, err := StageHostMountBytes([]byte(stagedHostMountConf), []byte(tt.installed), baselineBytes)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("StageHostMountBytes: %v", err)
			}
			got, hasKey := decodeHostMountKey(t, out)
			if hasKey != tt.wantKey {
				t.Fatalf("has key = %v, want %v (out=%s)", hasKey, tt.wantKey, out)
			}
			if tt.wantKey && got != tt.wantValue {
				t.Fatalf("enable_host_mount = %v, want %v", got, tt.wantValue)
			}
		})
	}
}

func TestStageHostMountBytesFreshInstallKeepsStaged(t *testing.T) {
	out, err := StageHostMountBytes([]byte(stagedHostMountConf), nil, nil)
	if err != nil {
		t.Fatalf("StageHostMountBytes: %v", err)
	}
	if string(out) != stagedHostMountConf {
		t.Fatalf("fresh install changed staged config:\n%s", out)
	}
}

func TestStageHostMountBytesRejectsStagedWithoutExtraConf(t *testing.T) {
	if _, err := StageHostMountBytes([]byte("common:\n  http_port: 8089\n"), []byte("extra_conf:\n  enable_host_mount: false\n"), nil); err == nil {
		t.Fatal("expected error for staged config missing extra_conf")
	}
}

func TestStageHostMountFilePreservesModeAndContentsOnError(t *testing.T) {
	dir := t.TempDir()
	stagedPath := filepath.Join(dir, "staged.yaml")
	installedPath := filepath.Join(dir, "installed.yaml")
	if err := os.WriteFile(stagedPath, []byte(stagedHostMountConf), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stagedPath, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installedPath, []byte("extra_conf:\n  enable_host_mount: false  # keep off\n"), 0664); err != nil {
		t.Fatal(err)
	}

	if err := StageHostMountFile(stagedPath, installedPath, ""); err != nil {
		t.Fatalf("StageHostMountFile: %v", err)
	}
	info, err := os.Stat(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("mode = %o, want 0640", info.Mode().Perm())
	}
	data, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	got, hasKey := decodeHostMountKey(t, data)
	if !hasKey || got {
		t.Fatalf("enable_host_mount = %v (key=%v), want explicit false", got, hasKey)
	}

	before, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installedPath, []byte("extra_conf:\n  enable_host_mount: \"false\"\n"), 0664); err != nil {
		t.Fatal(err)
	}
	if err := StageHostMountFile(stagedPath, installedPath, ""); err == nil {
		t.Fatal("expected error for non-boolean installed value")
	}
	after, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("staged file modified on error:\nbefore=%s\nafter=%s", before, after)
	}
}
