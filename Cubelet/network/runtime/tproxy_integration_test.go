//go:build linux && tproxy

// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/systemnet"
)

// TestEgressTPROXY runs in the disposable network and mount namespaces set
// up by CubeEgress/tests/tproxy.sh. Only VM creation is replaced by a veth.
func TestEgressTPROXY(t *testing.T) {
	if os.Getenv("CUBE_TEST_TPROXY") != "1" {
		t.Skip("run make -C CubeEgress test-tproxy")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	link := func(name string) *net.Interface {
		t.Helper()
		dev, err := net.InterfaceByName(name)
		check(err)
		return dev
	}
	tap, gw, node := link("tap-l7"), link("cube-dev"), link("uplink")
	gatewayMAC, err := net.ParseMAC("02:00:00:00:00:02")
	check(err)
	cfg := DefaultConfig()
	cfg.CIDR = os.Getenv("CUBE_SANDBOX_NETWORK_CIDR")
	cubevs.SetPolicySnapshotDir(t.TempDir())
	_, err = initCubeVS(cfg, &systemnet.HostDevice{
		Index: node.Index, Name: node.Name, Mac: node.HardwareAddr, GatewayMac: gatewayMAC,
		IP: net.ParseIP("198.51.100.1").To4(), IPMask: net.CIDRMask(24, 32),
	}, &systemnet.CubeDev{
		Index: gw.Index, Name: gw.Name, Mac: gw.HardwareAddr, IP: net.ParseIP("10.30.0.1").To4(),
	})
	check(err)
	check(cubevs.AttachFilter(uint32(tap.Index)))

	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	t.Cleanup(cancel)
	stopProxy := startTestEgress(t, ctx, "")
	waitForProxy(t, ctx, "ready")
	controller, _ := newGlobalEgressController(t)
	controller.cubevsAdapter = newRealCubeVSAdapter()
	controller.cubeEgressAdapter = newCubeEgressAdapterFromConfig(cfg)
	const id = "l7"
	state := registerActiveSandbox(t, controller, id, nil, nil)
	state.TapIfIndex = tap.Index
	check(controller.registerCubeVSTap(tap.Index, net.ParseIP(state.SandboxIP).To4(), id,
		&CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}}))
	testLegacyHandoff(t, ctx, controller, state)

	// The ninth port must be steered. The CIDR permits direct SNAT to .2
	// but not .130, and cannot override inspection or a failed path check.
	// Host authority must compile to the same bare name in both data planes.
	host, scheme, port, path := "*.example.test:19443", "https", 19443, "/ok"
	p := &CubeNetworkConfig{
		DenyOut: []string{"0.0.0.0/0"},
		AllowOut: []string{"198.51.100.0/25", "keep.example.test:19443:https",
			"drop.example.test:19443:https", "keep.example.test:19993:https"},
		Rules: []*EgressRule{{
			Name:  "inspect",
			Match: &EgressRuleMatch{Host: &host, Scheme: &scheme, Port: &port, Path: &path},
			Action: &EgressRuleAction{Allow: true, Inject: []*EgressRuleInject{
				{Header: "X-Inspection", Secret: "inspected"},
			}},
		}},
	}
	for n := 18080; n < 18086; n++ {
		p.AllowOut = append(p.AllowOut, fmt.Sprintf("keep.example.test:%d:http", n))
	}
	update := func() {
		t.Helper()
		check(controller.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: p}))
	}
	update()
	stopProxy()
	p = cloneCubeNetworkConfig(p)
	p.AllowOut = append(p.AllowOut, "keep.example.test:18086:http")
	testProxyRestart(t, ctx, controller, state, p)
	cubevs.StartSessionReaper()
	runGuest := func(mode string, revoke func()) {
		t.Helper()
		probe := exec.CommandContext(ctx, "ip", "netns", "exec", "guest", "python3", "/test/tproxy_fixture.py", mode)
		probe.Stderr = os.Stderr
		stdout, err := probe.StdoutPipe()
		check(err)
		check(probe.Start())
		scanner := bufio.NewScanner(stdout)
		if !scanner.Scan() || scanner.Text() != "ready" {
			t.Fatalf("guest did not establish the expected streams: %v", probe.Wait())
		}
		start := time.Now()
		revoke()
		update()
		t.Logf("%s policy acknowledgement after revocation: %s", mode, time.Since(start))
		for scanner.Scan() {
			t.Log(scanner.Text())
		}
		check(scanner.Err())
		check(probe.Wait())
	}
	// Removing just this exact grant makes the broader rule mandatory.
	runGuest("guest", func() { p.AllowOut = slices.Delete(slices.Clone(p.AllowOut), 2, 3) })

	// No domain grants or deny-all. A change to deny_out alone must revoke
	// default access, while the explicit TCP grant keeps the other flow alive.
	httpPort := 18080
	p = &CubeNetworkConfig{
		AllowOut: []string{"198.51.100.2:19443:tcp"},
		Rules: []*EgressRule{
			{Name: "http", Match: &EgressRuleMatch{Host: stringPtr("inspect.example.test"), Scheme: stringPtr("http"), Port: &httpPort}},
			{Name: "https", Match: &EgressRuleMatch{Host: stringPtr("inspect.example.test"), Scheme: &scheme, Port: &port}},
		},
	}
	update()
	runGuest("fallback", func() { p.DenyOut = []string{"198.51.100.0/24"} })
}

func startTestEgress(t *testing.T, ctx context.Context, bootstrapURL string) func() {
	t.Helper()
	log, err := os.OpenFile("/tmp/proxy.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.CommandContext(ctx, "/usr/local/openresty/nginx/sbin/start.sh")
	cmd.Env = append(os.Environ(), "CUBE_EGRESS_BOOTSTRAP_URL="+bootstrapURL)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("stop CubeEgress: %v", err)
		}
	})
	t.Cleanup(stop)
	return stop
}

const testAdminURL = "http://127.0.0.1:9091/admin/v1/"

func waitForProxy(t *testing.T, ctx context.Context, endpoint string) {
	t.Helper()
	out, err := exec.CommandContext(ctx, "curl", "-fsS", "-o", "/dev/null", "--retry", "5",
		"--retry-all-errors", "--max-time", "3", testAdminURL+endpoint).CombinedOutput()
	if err != nil {
		t.Fatalf("waiting for CubeEgress %s: %v %s", endpoint, err, out)
	}
}

// Keep the real TC programs and sandbox running across a proxy restart.
// Bootstrap must recover only the committed revision, not the offline update.
func testProxyRestart(t *testing.T, ctx context.Context, c *NetworkController, state *managedState, next *CubeNetworkConfig) {
	t.Helper()
	previous, digest := state.PolicyRevision, state.PolicyDigest
	req := &UpdateNetworkPolicyRequest{SandboxID: state.SandboxID, CubeNetworkConfig: next}
	err := c.UpdateNetworkPolicy(ctx, req)
	if err == nil || state.policyPending || state.PolicyRevision != previous || state.PolicyDigest != digest {
		t.Fatalf("offline update: err=%v pending=%t revision=%d", err, state.policyPending, state.PolicyRevision)
	}
	saved, err := c.store.Load(state.SandboxID, StateFileSuccess)
	if err != nil || saved.PolicyRevision != state.PolicyRevision || saved.PolicyDigest != state.PolicyDigest {
		t.Fatalf("offline update changed the committed policy: %v", err)
	}
	policies, err := c.DumpEgressPolicies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-gate:
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"policies": policies}); err != nil {
			t.Errorf("write bootstrap dump: %v", err)
		}
	}))
	defer server.Close()
	defer release()
	startTestEgress(t, ctx, server.URL+"/v1/policies/dump")
	waitForProxy(t, ctx, "health")
	// An old sentinel and a broad CIDR grant coexist. While the dump is
	// blocked, the guest must get a proxy denial, not a direct SNAT response.
	expectOutput := func(want string, command ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, command[0], command[1:]...).CombinedOutput()
		if err != nil || string(out) != want {
			t.Fatalf("%v: got %q, want %s: %v", command, out, want, err)
		}
	}
	expectOutput("503", "curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "3", testAdminURL+"ready")
	expectOutput("403", "ip", "netns", "exec", "guest", "curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}",
		"--max-time", "3", "-H", "Host: keep.example.test:18080", "http://198.51.100.2:18080/")
	// Both paths reach the same origin. Only the proxy rejects an authority
	// whose port differs from the original destination, even with a CIDR grant.
	probeNinthPort := func(status string) {
		t.Helper()
		expectOutput(status, "ip", "netns", "exec", "guest", "curl", "-sS", "-o", "/dev/null",
			"-w", "%{http_code}", "--max-time", "3", "-H", "Host: keep.example.test:18085", "http://198.51.100.2:18086/")
	}
	probeNinthPort("200")
	release()
	waitForProxy(t, ctx, "ready")
	want := cubeegress.PolicyVersion{PolicyID: saved.SandboxID, Revision: saved.PolicyRevision, Digest: saved.PolicyDigest}
	if ok, err := c.checkEgressVersion(ctx, saved.SandboxIP, want); err != nil || !ok {
		t.Fatalf("bootstrap did not restore both replicas at revision %d: %v", want.Revision, err)
	}
	c.reconcilePolicies(ctx, true)
	if state.policyPending || state.PolicyRevision != want.Revision {
		t.Fatal("audit replayed the failed update")
	}
	probeNinthPort("200")
	if err := c.UpdateNetworkPolicy(ctx, req); err != nil || state.PolicyRevision != previous+1 {
		t.Fatalf("explicit retry: err=%v revision=%d", err, state.PolicyRevision)
	}
	probeNinthPort("403")
	t.Logf("proxy restored committed revision %d; only explicit retry changed steering", want.Revision)
}

// Simulate a pre-versioned sandbox with an unexpired DNS grant in the pinned
// trie. Use fresh connections to distinguish the staged and confirmed policies.
func testLegacyHandoff(t *testing.T, ctx context.Context, c *NetworkController, state *managedState) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	probe := func(port int, allowed bool) {
		t.Helper()
		url := fmt.Sprintf("http://198.51.100.2:%d/", port)
		out, err := exec.CommandContext(ctx, "ip", "netns", "exec", "guest",
			"curl", "-fsS", "--max-time", "2", url).CombinedOutput()
		if allowed {
			check(err)
			if string(out) != fmt.Sprintf("198.51.100.2:%d:0", port) {
				t.Fatalf("unexpected origin response: %q", out)
			}
			return
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 7 {
			t.Fatalf("expected connection refusal for %s: %v %s", url, err, out)
		}
	}
	outer, err := ebpf.LoadPinnedMap("/sys/fs/bpf/"+cubevs.MapNameAllowOutV3, nil)
	check(err)
	defer outer.Close()
	var inner *ebpf.Map
	check(outer.Lookup(uint32(state.TapIfIndex), &inner))
	defer inner.Close()
	// Legacy lpm_key_v3 and net_policy_value_v3, with expires_at_ns in the future.
	var key [12]byte
	var value [16]byte
	binary.NativeEndian.PutUint32(key[:], 32)
	copy(key[4:], net.ParseIP("198.51.100.2").To4())
	binary.NativeEndian.PutUint64(value[:], ^uint64(0))
	value[10] = 32 // key_prefixlen
	check(inner.Put(key, value))
	probe(18080, true)

	static := []string{"198.51.100.2:19090:tcp", "keep.example.test:19443:https"}
	state.CubeNetworkConfig = &CubeNetworkConfig{
		DenyOut:  []string{"0.0.0.0/0"},
		AllowOut: append(slices.Clone(static), "old.example.test:18080:tcp", "old.example.test:53:udp", "old.example.test:icmp"),
	}
	check(c.store.RewriteSuccess(&state.persistedState))
	check(c.recoverPolicy(state))
	if !slices.Equal(state.CubeNetworkConfig.AllowOut, static) || state.PolicyRevision != 1 {
		t.Fatalf("unexpected migrated policy: %+v revision=%d", state.CubeNetworkConfig, state.PolicyRevision)
	}
	check(c.restoreRecoveredCubeVS(state, true))
	check(c.store.RewriteSuccess(&state.persistedState))
	if err := inner.Lookup(key, &value); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("legacy grant survived staging: %v", err)
	}
	// Simulate a proxy that has not started yet. A failed first delivery
	// must leave the TAP closed and eligible for the next maintenance pass.
	proxy := c.cubeEgressAdapter
	c.cubeEgressAdapter = cubeegress.New("http://127.0.0.1:1", time.Second)
	if err := c.reconcilePolicy(ctx, state); err == nil || !state.policyPending {
		t.Fatalf("missing proxy did not leave migration pending: %v", err)
	}
	probe(18080, false)
	probe(19090, false)
	c.cubeEgressAdapter = proxy
	c.reconcilePolicies(ctx, false)
	if state.policyPending || state.PolicyRevision != 1 {
		t.Fatal("maintenance did not finish migrating the original revision")
	}
	probe(18080, false)
	probe(19090, true)
	t.Log("legacy DNS row removed; static IP grant restored only after proxy confirmation")
}
