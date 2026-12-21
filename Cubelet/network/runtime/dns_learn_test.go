// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func TestDNSLearnServerIPCheckSyncAndRetry(t *testing.T) {
	c := newCreateTestController(t, nil)
	fake := c.cubevsAdapter.(*fakeCubeVSAdapter)

	if err := c.syncDNSLearnServerIPCheck(true); err != nil {
		t.Fatal(err)
	}
	if err := c.syncDNSLearnServerIPCheck(true); err != nil {
		t.Fatal(err)
	}
	if len(fake.syncedDNSLearnChecks) != 2 || !fake.syncedDNSLearnChecks[1] {
		t.Fatalf("unchanged switch skipped reconciliation: %+v", fake.syncedDNSLearnChecks)
	}

	fake.syncDNSLearnErr = errors.New("map update failed")
	if err := c.syncDNSLearnServerIPCheck(false); err == nil {
		t.Fatal("failed update must return error")
	}
	if c.dnsLearnCheckLastErr == "" {
		t.Fatal("failed update must record error")
	}
	if err := c.syncInitialDNSLearnServerIPCheck(true); err == nil {
		t.Fatal("initial sync must fail closed")
	}
	fake.syncDNSLearnErr = nil
	if err := c.syncInitialDNSLearnServerIPCheck(false); err != nil {
		t.Fatalf("initial sync failed after recovery: %v", err)
	}
	if c.dnsLearnCheckLastErr != "" || fake.syncedDNSLearnChecks[len(fake.syncedDNSLearnChecks)-1] {
		t.Fatalf("rollback failed: err=%q syncs=%v", c.dnsLearnCheckLastErr, fake.syncedDNSLearnChecks)
	}
}

func TestDNSLearnServerIPCheckWatcher(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf.yaml")
	if err := os.WriteFile(path, []byte("common:\n  dns_learn_server_ip_check_enabled: true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := cubeletconfig.Init(path, false); err != nil {
		t.Fatal(err)
	}
	if !cubeletconfig.GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("expected loaded switch to be true")
	}

	for name, interval := range map[string]time.Duration{"notification": time.Hour, "periodic": 10 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			c := newCreateTestController(t, nil)
			fake := c.cubevsAdapter.(*fakeCubeVSAdapter)
			fake.dnsLearnSynced = make(chan struct{}, 1)
			ctx, cancel := context.WithCancel(context.Background())
			notifyCh := make(chan struct{}, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.watchNodeNetworkConfig(ctx, interval, notifyCh)
			}()
			defer func() { cancel(); <-done }()
			if name == "notification" {
				nodeNetworkConfigWatcher{notifyCh: notifyCh}.OnEvent(nil)
			}
			select {
			case <-fake.dnsLearnSynced:
			case <-time.After(2 * time.Second):
				t.Fatal("watcher did not reconcile")
			}
			if len(fake.syncedDNSLearnChecks) == 0 || !fake.syncedDNSLearnChecks[len(fake.syncedDNSLearnChecks)-1] {
				t.Fatalf("watcher synced %v, want true", fake.syncedDNSLearnChecks)
			}
		})
	}
}
