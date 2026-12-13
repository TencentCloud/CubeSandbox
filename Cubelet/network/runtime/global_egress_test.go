// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/systemnet"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func TestBuildGlobalEgressPolicyOptionsAggregationAndDisabled(t *testing.T) {
	common := &cubeletconfig.CommonConf{
		DefaultDNSServers: []string{"10.96.0.10", "2001:4860:4860::8888"},
		OperatorAllowOut:  []string{"10.200.0.5:443:tcp", "10.201.0.0/24"},
	}
	spec := globalegress.DefaultSpec()
	spec.AllowOut = []string{"10.30.0.5:8080:tcp", "10.30.0.5:icmp"}
	nodeLocal := []string{"192.168.100.5/32", "192.168.0.0/18", "100.64.10.2/32"}

	opts, err := BuildGlobalEgressPolicyOptions(spec, common, nodeLocal)
	if err != nil {
		t.Fatalf("BuildGlobalEgressPolicyOptions failed: %v", err)
	}

	for _, want := range []string{"0.0.0.0/8", "169.254.0.0/16", "192.168.100.5/32", "192.168.0.0/18", "100.64.10.2/32"} {
		if !slices.Contains(opts.DenyOut, want) {
			t.Fatalf("DenyOut missing %q: %v", want, opts.DenyOut)
		}
	}

	wantAllow := []string{
		"10.200.0.5:443:tcp",
		"10.201.0.0/24",
		"10.30.0.5:8080:tcp",
		"10.30.0.5:icmp",
		"10.96.0.10:53:tcp",
		"10.96.0.10:53:udp",
	}
	if !slices.Equal(opts.AllowOut, wantAllow) {
		t.Fatalf("AllowOut = %v, want %v", opts.AllowOut, wantAllow)
	}

	// Enabled=false empties BOTH maps regardless of configured rules/node-local/DNS.
	disabled := spec
	disabled.Enabled = false
	optsDisabled, err := BuildGlobalEgressPolicyOptions(disabled, common, nodeLocal)
	if err != nil {
		t.Fatalf("BuildGlobalEgressPolicyOptions(disabled) failed: %v", err)
	}
	if len(optsDisabled.DenyOut) != 0 || len(optsDisabled.AllowOut) != 0 {
		t.Fatalf("expected empty maps when enabled=false, got deny=%v allow=%v", optsDisabled.DenyOut, optsDisabled.AllowOut)
	}

	// Turning auto flags off suppresses default DNS and node-local CIDRs.
	optsOff, err := BuildGlobalEgressPolicyOptions(globalegress.Spec{
		Enabled:             true,
		DenyOut:             []string{},
		AllowOut:            []string{},
		AutoAllowDefaultDNS: false,
		AutoDenyNodeLocal:   false,
	}, common, nodeLocal)
	if err != nil {
		t.Fatalf("BuildGlobalEgressPolicyOptions(off) failed: %v", err)
	}
	if len(optsOff.DenyOut) != 0 {
		t.Fatalf("expected empty DenyOut, got %v", optsOff.DenyOut)
	}
	if slices.Contains(optsOff.AllowOut, "10.96.0.10:53:udp") {
		t.Fatalf("expected default DNS omitted when auto_allow_default_dns=false, got %v", optsOff.AllowOut)
	}
	if !slices.Contains(optsOff.AllowOut, "10.200.0.5:443:tcp") {
		t.Fatalf("expected operator_allow_out still folded, got %v", optsOff.AllowOut)
	}

	// Invalid policy entries fail closed.
	if _, err := BuildGlobalEgressPolicyOptions(globalegress.Spec{
		Enabled: true,
		DenyOut: []string{"not-a-cidr"},
	}, nil, nil); err == nil {
		t.Fatal("expected error for invalid deny_out entry")
	}
}

func TestSyncGlobalEgressPolicyFailClosedDefaultReloadRollbackAndWatch(t *testing.T) {
	cubeletconfig.ResetGlobalEgressAppliedStatus()
	t.Cleanup(cubeletconfig.ResetGlobalEgressAppliedStatus)

	dir := t.TempDir()
	policyPath := filepath.Join(dir, globalegress.PolicyFileName)

	c := newCreateTestController(t, nil)
	c.cfg.GlobalEgressPolicyPath = policyPath
	c.nodeLocalDenyCIDRs = []string{"10.1.2.3/32"}
	fake := c.cubevsAdapter.(*fakeCubeVSAdapter)

	cfg := &cubeletconfig.Config{
		Common: &cubeletconfig.CommonConf{
			DefaultDNSServers: []string{"119.29.29.29"},
		},
	}

	// 1. Missing policy file falls back fail-closed to RFC 6890 defaults (revision=0).
	if err := c.SyncGlobalEgressPolicy(cfg); err != nil {
		t.Fatalf("SyncGlobalEgressPolicy (missing file): %v", err)
	}
	st := cubeletconfig.GetGlobalEgressAppliedStatus()
	if !st.Synced || st.AppliedRevision != 0 || st.DenyCount == 0 || st.LastError != "" {
		t.Fatalf("unexpected default status: %+v", st)
	}
	if len(fake.syncedGlobalPolicies) != 1 {
		t.Fatalf("expected 1 sync call, got %d", len(fake.syncedGlobalPolicies))
	}

	// 2. Atomic policy file creation applies revision=2.
	writePolicy := func(pf globalegress.PolicyFile) {
		t.Helper()
		raw, err := globalegress.MarshalPolicyFile(pf)
		if err != nil {
			t.Fatal(err)
		}
		tmp := policyPath + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, policyPath); err != nil {
			t.Fatal(err)
		}
	}

	pfRev2 := globalegress.PolicyFile{
		Revision: 2,
		Spec: globalegress.Spec{
			Enabled:             true,
			DenyOut:             []string{"10.0.0.0/8"},
			AllowOut:            []string{"10.0.0.5:443:tcp"},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   false,
		},
	}
	writePolicy(pfRev2)
	if err := c.SyncGlobalEgressPolicy(cfg); err != nil {
		t.Fatalf("SyncGlobalEgressPolicy (rev 2): %v", err)
	}
	st = cubeletconfig.GetGlobalEgressAppliedStatus()
	if st.AppliedRevision != 2 || st.DenyCount != 1 || st.AllowCount != 3 || st.LastError != "" {
		t.Fatalf("unexpected rev=2 status: %+v", st)
	}
	if len(fake.syncedGlobalPolicies) != 2 {
		t.Fatalf("expected 2 sync calls, got %d", len(fake.syncedGlobalPolicies))
	}

	// Idempotent sync does not re-write BPF maps.
	if err := c.SyncGlobalEgressPolicy(cfg); err != nil {
		t.Fatalf("idempotent sync: %v", err)
	}
	if len(fake.syncedGlobalPolicies) != 2 {
		t.Fatalf("expected idempotent sync to skip BPF write, got %d calls", len(fake.syncedGlobalPolicies))
	}

	// 3. A -> B (corrupt file) -> A rollback: corrupt file preserves rev=2 and sets LastError;
	//    rolling back to rev=2 re-syncs and clears LastError!
	if err := os.WriteFile(policyPath, []byte(`{"revision":3`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.SyncGlobalEgressPolicy(cfg); err == nil {
		t.Fatal("expected error for truncated policy file")
	}
	stErr := cubeletconfig.GetGlobalEgressAppliedStatus()
	if stErr.AppliedRevision != 2 || stErr.LastError == "" {
		t.Fatalf("expected rev=2 preserved and LastError set, got %+v", stErr)
	}

	writePolicy(pfRev2)
	if err := c.SyncGlobalEgressPolicy(cfg); err != nil {
		t.Fatalf("rollback to rev=2 failed: %v", err)
	}
	stRecovered := cubeletconfig.GetGlobalEgressAppliedStatus()
	if stRecovered.AppliedRevision != 2 || stRecovered.LastError != "" {
		t.Fatalf("expected LastError cleared on rollback to rev=2, got %+v", stRecovered)
	}

	// 4. Watcher reacts to atomic rename for enabled=false (rev=3 -> empty maps).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.globalEgressWatchInterval = 50 * time.Millisecond
	c.startGlobalEgressPolicyWatcher(ctx)

	pfRev3 := pfRev2
	pfRev3.Revision = 3
	pfRev3.Spec.Enabled = false
	writePolicy(pfRev3)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur := cubeletconfig.GetGlobalEgressAppliedStatus()
		if cur.AppliedRevision == 3 && cur.DenyCount == 0 && cur.AllowCount == 0 && cur.LastError == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("watcher did not converge to rev=3 enabled=false: %+v", cubeletconfig.GetGlobalEgressAppliedStatus())
}

func TestWithOperatorAllowOutSkipsL7ConflictingTCPPort(t *testing.T) {
	host := "10.20.0.5"
	port8443 := 8443
	schemeHTTPS := "https"
	cfg := &CubeNetworkConfig{
		Rules: []*EgressRule{
			{
				Name: "l7-https-8443",
				Match: &EgressRuleMatch{
					Host:   &host,
					Port:   &port8443,
					Scheme: &schemeHTTPS,
				},
			},
			{
				Name: "l7-default-ports",
				Match: &EgressRuleMatch{
					Host: &host,
				},
			},
		},
	}

	got := withOperatorAllowOut(cfg, []string{
		"10.20.0.5:8443:tcp", // conflicts with explicit L7 port 8443 -> skipped
		"10.20.0.5:443:tcp",  // conflicts with legacy L7 default 443 -> skipped
		"10.20.0.5:80:tcp",   // conflicts with legacy L7 default 80 -> skipped
		"10.20.0.5:5432:tcp", // distinct TCP port -> kept
		"10.20.0.5:53:udp",   // UDP -> kept
		"10.20.0.0/24",       // CIDR -> kept
	})

	want := []string{"10.20.0.5:5432:tcp", "10.20.0.5:53:udp", "10.20.0.0/24"}
	if !slices.Equal(got.AllowOut, want) {
		t.Fatalf("withOperatorAllowOut AllowOut = %v, want %v", got.AllowOut, want)
	}

	if _, err := cubeVSTapRegistration(got); err != nil {
		t.Fatalf("cubeVSTapRegistration rejected composed policy: %v", err)
	}
}

func TestCollectNodeLocalGlobalDenyCIDRsAndHotswapOperatorAllowOut(t *testing.T) {
	got := collectNodeLocalGlobalDenyCIDRs(
		Config{CIDR: "192.168.0.0/18", CubeRouterCIDR: "100.64.0.0/24"},
		nil,
		nil,
	)
	want := []string{"100.64.0.0/24", "192.168.0.0/18"}
	if !slices.Equal(got, want) {
		t.Fatalf("collectNodeLocalGlobalDenyCIDRs = %v, want %v", got, want)
	}

	c := newCreateTestController(t, nil)
	c.cfg.OperatorAllowOut = []string{"10.1.0.1/32"}
	if !slices.Equal(c.getOperatorAllowOut(), []string{"10.1.0.1/32"}) {
		t.Fatalf("before sync getOperatorAllowOut = %v", c.getOperatorAllowOut())
	}

	watcher := &globalEgressConfigWatcher{controller: c}
	updatedCfg := &cubeletconfig.Config{
		Common: &cubeletconfig.CommonConf{
			OperatorAllowOut: []string{"10.2.0.2:443:tcp"},
		},
	}
	if !watcher.OnEventResult(updatedCfg) {
		t.Fatal("expected OnEventResult to succeed")
	}
	if !slices.Equal(c.getOperatorAllowOut(), []string{"10.2.0.2:443:tcp"}) {
		t.Fatalf("after sync getOperatorAllowOut = %v, want [10.2.0.2:443:tcp]", c.getOperatorAllowOut())
	}

	fake := c.cubevsAdapter.(*fakeCubeVSAdapter)
	fake.syncGlobalPolicyErr = errors.New("map busy")
	updatedCfg2 := &cubeletconfig.Config{
		Common: &cubeletconfig.CommonConf{
			OperatorAllowOut: []string{"10.2.0.3:443:tcp"},
		},
	}
	if watcher.OnEventResult(updatedCfg2) {
		t.Fatal("expected OnEventResult to return false on adapter sync error")
	}
}

func TestCollectNodeLocalGlobalDenyCIDRsWithDeviceAndCubeRouter(t *testing.T) {
	got := collectNodeLocalGlobalDenyCIDRs(
		Config{CIDR: "192.168.0.1/18", CubeRouterCIDR: "100.64.0.1/24"},
		&systemnet.HostDevice{Name: "eth0", IP: net.ParseIP("9.135.152.214")},
		&systemnet.CubeRouter{Name: "cube-router", NATIP: net.ParseIP("100.64.0.2")},
	)
	want := []string{
		"100.64.0.0/24",
		"100.64.0.2/32",
		"192.168.0.0/18",
		"9.135.152.214/32",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("collectNodeLocalGlobalDenyCIDRs(device+router) = %v, want %v", got, want)
	}

	dup := collectNodeLocalGlobalDenyCIDRs(
		Config{CIDR: "192.168.0.0/18"},
		&systemnet.HostDevice{Name: "eth0", IP: net.ParseIP("10.0.0.5")},
		&systemnet.CubeRouter{Name: "cube-router", NATIP: net.ParseIP("10.0.0.5")},
	)
	wantDup := []string{"10.0.0.5/32", "192.168.0.0/18"}
	if !slices.Equal(dup, wantDup) {
		t.Fatalf("collectNodeLocalGlobalDenyCIDRs(dedup) = %v, want %v", dup, wantDup)
	}

	v6 := collectNodeLocalGlobalDenyCIDRs(
		Config{CIDR: "192.168.0.0/18"},
		&systemnet.HostDevice{Name: "eth0", IP: net.ParseIP("2001:db8::1")},
		&systemnet.CubeRouter{Name: "cube-router", NATIP: nil},
	)
	wantV6 := []string{"192.168.0.0/18"}
	if !slices.Equal(v6, wantV6) {
		t.Fatalf("collectNodeLocalGlobalDenyCIDRs(ipv6/nil) = %v, want %v", v6, wantV6)
	}
}
