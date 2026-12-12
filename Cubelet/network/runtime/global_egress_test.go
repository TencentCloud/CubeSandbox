package runtime

import (
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/systemnet"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func TestBuildGlobalEgressPolicyOptionsAggregation(t *testing.T) {
	common := &cubeletconfig.CommonConf{
		DefaultDNSServers: []string{"10.96.0.10", "2001:4860:4860::8888"},
		OperatorAllowOut:  []string{"10.200.0.5:443:tcp", "10.201.0.0/24"},
		GlobalEgressPolicy: &cubeletconfig.GlobalEgressPolicyConf{
			AllowOut: []string{"10.30.0.5:8080:tcp", "10.30.0.5:icmp"},
		},
	}
	nodeLocal := []string{"192.168.100.5/32", "192.168.0.0/18", "100.64.10.2/32"}

	opts, err := BuildGlobalEgressPolicyOptions(common, nodeLocal)
	if err != nil {
		t.Fatalf("BuildGlobalEgressPolicyOptions failed: %v", err)
	}

	// Defaults + node-local CIDRs all present in DenyOut.
	for _, want := range []string{"0.0.0.0/8", "169.254.0.0/16", "192.168.100.5/32", "192.168.0.0/18", "100.64.10.2/32"} {
		if !slices.Contains(opts.DenyOut, want) {
			t.Fatalf("DenyOut missing %q: %v", want, opts.DenyOut)
		}
	}

	// All 3 allowlist sources aggregated; IPv6 DNS ignored.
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

	// Turning auto flags off suppresses default DNS and node-local CIDRs.
	no := false
	emptyDeny := []string{}
	common.GlobalEgressPolicy.DenyOut = &emptyDeny
	common.GlobalEgressPolicy.AutoAllowDefaultDNS = &no
	common.GlobalEgressPolicy.AutoDenyNodeLocal = &no
	optsOff, err := BuildGlobalEgressPolicyOptions(common, nodeLocal)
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

	// Invalid policy entries fail closed instead of being silently dropped.
	badDeny := []string{"not-a-cidr"}
	if _, err := BuildGlobalEgressPolicyOptions(&cubeletconfig.CommonConf{
		GlobalEgressPolicy: &cubeletconfig.GlobalEgressPolicyConf{DenyOut: &badDeny},
	}, nil); err == nil {
		t.Fatal("expected error for invalid deny_out entry")
	}
}

func TestSyncGlobalEgressPolicyFromConfigStatusReporting(t *testing.T) {
	c := newCreateTestController(t, nil)
	c.nodeLocalDenyCIDRs = []string{"10.1.2.3/32"}
	fake := c.cubevsAdapter.(*fakeCubeVSAdapter)

	cfg := &cubeletconfig.Config{
		Common: &cubeletconfig.CommonConf{
			DefaultDNSServers: []string{"119.29.29.29"},
		},
	}
	if err := c.SyncGlobalEgressPolicyFromConfig(cfg); err != nil {
		t.Fatalf("SyncGlobalEgressPolicyFromConfig failed: %v", err)
	}
	st := cubeletconfig.GetGlobalEgressAppliedStatus()
	wantHash, err := cubeletconfig.ComputeGlobalEgressSpecHash(nil)
	if err != nil {
		t.Fatalf("ComputeGlobalEgressSpecHash: %v", err)
	}
	if st.SpecHash != wantHash || st.LastError != "" {
		t.Fatalf("unexpected applied status: %+v", st)
	}
	if len(fake.syncedGlobalPolicies) != 1 {
		t.Fatalf("expected 1 sync call, got %d", len(fake.syncedGlobalPolicies))
	}

	// On subsequent failure, preserve prior SpecHash and record LastError.
	fake.syncGlobalPolicyErr = errors.New("bpf map busy")
	customDeny := []string{"10.0.0.0/8"}
	cfgFail := &cubeletconfig.Config{
		Common: &cubeletconfig.CommonConf{
			GlobalEgressPolicy: &cubeletconfig.GlobalEgressPolicyConf{DenyOut: &customDeny},
		},
	}
	if err := c.SyncGlobalEgressPolicyFromConfig(cfgFail); err == nil {
		t.Fatal("expected error from failing adapter")
	}
	stFail := cubeletconfig.GetGlobalEgressAppliedStatus()
	if stFail.SpecHash != wantHash || stFail.LastError == "" {
		t.Fatalf("expected prior SpecHash %q preserved and LastError set, got %+v", wantHash, stFail)
	}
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

	// Verify CubeVS registration compiles cleanly without L7/L4 conflict error.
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

	// Unified operator_allow_out path: hotswap sync updates both global_allow_out
	// and per-sandbox getOperatorAllowOut().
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
	if watcher.OnEventResult(updatedCfg) {
		t.Fatal("expected OnEventResult to return false on adapter sync error")
	}
}

func TestCollectNodeLocalGlobalDenyCIDRsWithDeviceAndCubeRouter(t *testing.T) {
	// Distinct host IPv4 and cube-router NAT IPv4 are both collected as /32
	// alongside sandbox and cube-router CIDRs.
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

	// Identical host IP and NAT IP are deduplicated to one /32 entry.
	dup := collectNodeLocalGlobalDenyCIDRs(
		Config{CIDR: "192.168.0.0/18"},
		&systemnet.HostDevice{Name: "eth0", IP: net.ParseIP("10.0.0.5")},
		&systemnet.CubeRouter{Name: "cube-router", NATIP: net.ParseIP("10.0.0.5")},
	)
	wantDup := []string{"10.0.0.5/32", "192.168.0.0/18"}
	if !slices.Equal(dup, wantDup) {
		t.Fatalf("collectNodeLocalGlobalDenyCIDRs(dedup) = %v, want %v", dup, wantDup)
	}

	// Non-IPv4 (IPv6) and nil addresses on device/router are safely ignored.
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
