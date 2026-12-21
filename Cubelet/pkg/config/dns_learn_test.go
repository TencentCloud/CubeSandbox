// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/hotswap"
)

func TestDNSLearnServerIPCheckPackagedDefault(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "dynamicconf", "conf.yaml"))
	if err != nil {
		t.Fatalf("read packaged conf.yaml: %v", err)
	}
	var packaged Config
	if err := yaml.Unmarshal(data, &packaged); err != nil {
		t.Fatalf("unmarshal packaged conf.yaml: %v", err)
	}
	if packaged.Common == nil || !packaged.Common.DNSLearnServerIPCheckEnabled {
		t.Fatalf("packaged conf.yaml: want dns_learn_server_ip_check_enabled=true, got %+v", packaged.Common)
	}
}

func TestDNSLearnServerIPCheckMissingKeyIsFalse(t *testing.T) {
	var c Config
	if err := yaml.Unmarshal([]byte("common:\n  default_dns_servers: [1.1.1.1]\n"), &c); err != nil {
		t.Fatal(err)
	}
	if c.Common == nil || c.Common.DNSLearnServerIPCheckEnabled {
		t.Fatalf("missing key must stay false, got %+v", c.Common)
	}
}

func TestDNSLearnServerIPCheckRejectsInvalidValue(t *testing.T) {
	for _, raw := range []string{
		"common:\n  dns_learn_server_ip_check_enabled: invalid\n",
		"common:\n  dns_learn_server_ip_check_enabled: 1\n",
	} {
		var c Config
		if err := yaml.Unmarshal([]byte(raw), &c); err == nil {
			t.Fatalf("expected %q to fail", raw)
		}
	}
}

func TestDNSLearnServerIPCheckAcceptsBool(t *testing.T) {
	for _, raw := range []string{
		"common:\n  dns_learn_server_ip_check_enabled: true\n",
		"common:\n  dns_learn_server_ip_check_enabled: false\n",
	} {
		var c Config
		if err := yaml.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatalf("expected %q to succeed: %v", raw, err)
		}
	}
}

func TestDNSLearnServerIPCheckHotReload(t *testing.T) {
	prev := cfg.Swap(nil)
	t.Cleanup(func() { cfg.Store(prev) })

	if GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("nil config must report the switch as false")
	}

	l := &listener{}
	l.OnEvent(&Config{Common: &CommonConf{DNSLearnServerIPCheckEnabled: true}})
	if !GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("expected hot-reloaded switch to be true")
	}

	l.OnEvent(&Config{Common: &CommonConf{DNSLearnServerIPCheckEnabled: false}})
	if GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("expected hot-reloaded switch to be false")
	}
}

func TestDNSLearnServerIPCheckFileHotReloadFailClosed(t *testing.T) {
	prevCfg := cfg.Swap(nil)
	listenerMutex.Lock()
	prevListeners := append([]Watcher(nil), listeners...)
	listeners = nil
	listenerMutex.Unlock()
	t.Cleanup(func() {
		listenerMutex.Lock()
		listeners = prevListeners
		listenerMutex.Unlock()
		cfg.Store(prevCfg)
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "conf.yaml")
	initial := "common:\n  dns_learn_server_ip_check_enabled: true\n"
	if err := os.WriteFile(path, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}

	w, err := hotswap.NewWatcher(path, 60, &Config{})
	if err != nil {
		t.Fatal(err)
	}
	w.AppendWatcher(&listener{})
	data, err := w.Init()
	if err != nil {
		t.Fatalf("watcher.Init: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	initCfg, err := preHandle(data.(*Config))
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(initCfg); err != nil {
		t.Fatal(err)
	}
	cfg.Store(initCfg)
	if !GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("expected initial switch to be true")
	}

	reloaded := make(chan bool, 4)
	AppendConfigWatcher(funcWatcher(func(c *Config) {
		if c != nil && c.Common != nil {
			reloaded <- c.Common.DNSLearnServerIPCheckEnabled
		}
	}))

	for name, bad := range map[string]string{
		"truncate_empty": "",
		"comment_only":   "# writing...\n",
		"missing_common": "host:\n  scheduler_label: s1\n",
		"invalid_bool":   "common:\n  dns_learn_server_ip_check_enabled: invalid\n",
	} {
		if err := os.WriteFile(path, []byte(bad), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		select {
		case got := <-reloaded:
			t.Fatalf("%s: bad config unexpectedly reloaded: %v", name, got)
		case <-time.After(150 * time.Millisecond):
		}
		if !GetDNSLearnServerIPCheckEnabled() {
			t.Fatalf("%s: active switch was wiped", name)
		}
	}

	updated := "common:\n  dns_learn_server_ip_check_enabled: false\n"
	if err := os.WriteFile(path, []byte(updated), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloaded:
		if got {
			t.Fatal("expected reloaded switch to be false")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for valid hot-reload")
	}
	if GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("valid reload must update the active switch")
	}
}
