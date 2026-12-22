// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/urfave/cli/v2"
	"gopkg.in/yaml.v3"

	pkgconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func TestConfigStageCommand(t *testing.T) {
	packaged, err := os.ReadFile("../../../../dynamicconf/conf.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	staged := filepath.Join(dir, "conf.yaml")
	installed := filepath.Join(dir, "installed.yaml")
	if err := os.WriteFile(staged, packaged, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("host:\n  scheduler_label: pool-a\n  quota:\n    mcpu_limit: 8000\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	app := &cli.App{Commands: []*cli.Command{Command}, Writer: &output, ErrWriter: &output}
	if err := app.Run([]string{"cubecli", "config", "stage", "--staged=" + staged, "--installed=" + installed}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	var got pkgconfig.Config
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.HostConf == nil || got.HostConf.SchedulerLabel != "pool-a" || got.HostConf.Quota.Cpu != 8000 {
		t.Fatalf("host settings not preserved: %+v", got.HostConf)
	}
	if err := app.Run([]string{"cubecli", "config", "stage"}); err == nil {
		t.Fatal("expected missing --staged error")
	}
}
