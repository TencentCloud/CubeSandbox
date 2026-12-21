// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
)

func assertBootstrapDeny(t *testing.T, vs *fakeCubeVSAdapter) {
	t.Helper()
	if len(vs.updatedPolicies) != 1 {
		t.Fatalf("expected a single temporary policy, got %v", vs.updatedPolicies)
	}
	opts := vs.updatedPolicies[0].opts
	if opts.AllowOut != nil || opts.L7AllowOut != nil || opts.L7SteerPorts != nil ||
		opts.DenyOut == nil || !slices.Equal(*opts.DenyOut, []string{"0.0.0.0/0"}) {
		t.Fatalf("expected deny-all before proxy confirmation, got %+v", opts)
	}
}

func TestReconcileOfflineProbesOnceAndRestoresLocalTAP(t *testing.T) {
	ctx := context.Background()
	c := newRecoverTestController(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/admin/v1/ready" {
			t.Errorf("unexpected request while offline: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	c.cubeEgressAdapter = cubeegress.New(server.URL, time.Second)
	local := &managedState{persistedState: persistedState{
		SandboxID: "local", TapIfIndex: 7, CubeNetworkConfig: &CubeNetworkConfig{AllowOut: []string{"192.0.2.1"}},
	}, policyPending: true}
	c.states[local.SandboxID] = local
	if !c.reconcilePolicies(ctx, true) || requests.Load() != 0 || local.policyPending {
		t.Fatal("local-only recovery should not probe the proxy")
	}

	local.policyPending = true
	for i := 0; i < 1000; i++ {
		st := newEgressPolicyTestState()
		st.SandboxID = fmt.Sprintf("sb-%d", i)
		st.SandboxIP = fmt.Sprintf("10.0.%d.%d", i/256, i%256)
		st.PolicyRevision, st.PolicyDigest = 7, "installed"
		st.policyPending = i%2 == 0 // Mix recovery and ordinary audits.
		c.states[st.SandboxID] = st
	}
	if c.reconcilePolicies(ctx, true) {
		t.Fatal("failed readiness probe must leave the full audit due")
	}
	updates := c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies
	if requests.Load() != 1 || local.policyPending || len(updates) != 2 || updates[1].ifindex != 7 {
		t.Fatalf("requests=%d pending=%t TAP updates=%d", requests.Load(), local.policyPending, len(updates))
	}
	for i := 0; i < 1000; i++ {
		st := c.states[fmt.Sprintf("sb-%d", i)]
		if st.policyPending != (i%2 == 0) || st.PolicyRevision != 7 {
			t.Fatalf("offline round changed %s", st.SandboxID)
		}
	}
}

func TestReconcileAfterReadyIsolatesPolicyFailures(t *testing.T) {
	c := newRecoverTestController(t)
	for i, id := range []string{"unavailable", "conflict", "healthy"} {
		st := newEgressPolicyTestState()
		st.SandboxID, st.SandboxIP = id, fmt.Sprintf("10.0.0.%d", i+1)
		if err := preparePolicy(&st.persistedState, false); err != nil {
			t.Fatal(err)
		}
		st.policyPending = id != "unavailable"
		c.states[id] = st
	}
	healthy := c.states["healthy"]
	var probes, reads atomic.Int32
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s after failed read", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/admin/v1/ready" {
			probes.Add(1)
			return
		}
		reads.Add(1)
		switch {
		case offline.Load(), r.URL.Path == "/admin/v1/policies/10.0.0.1":
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/admin/v1/policies/10.0.0.2":
			w.WriteHeader(http.StatusConflict)
		case r.URL.Path == "/admin/v1/policies/10.0.0.3":
			_ = json.NewEncoder(w).Encode(cubeegress.PolicyStatus{
				PolicyVersion:  cubeegress.PolicyVersion{PolicyID: healthy.SandboxID, Revision: healthy.PolicyRevision, Digest: healthy.PolicyDigest},
				StreamPolicyID: healthy.SandboxID, StreamRevision: healthy.PolicyRevision, StreamDigest: healthy.PolicyDigest,
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	c.cubeEgressAdapter = cubeegress.New(server.URL, time.Second)
	// The proxy can go offline after a successful readiness check.
	offline.Store(true)
	if !c.reconcilePolicies(context.Background(), true) {
		t.Fatal("individual policy failures must not reschedule a full audit")
	}
	if probes.Load() != 1 || reads.Load() != 3 || !healthy.policyPending || len(c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies) != 0 {
		t.Fatalf("mid-round outage: probes=%d reads=%d", probes.Load(), reads.Load())
	}
	offline.Store(false)
	c.reconcilePolicies(context.Background(), true)
	if probes.Load() != 2 || reads.Load() != 6 || c.states["unavailable"].policyPending || !c.states["conflict"].policyPending ||
		healthy.policyPending || len(c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies) != 1 {
		t.Fatalf("expected only healthy TAP restored; probes=%d reads=%d", probes.Load(), reads.Load())
	}
}

func TestBackgroundPutUnavailableRequiresReadback(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			c := newRecoverTestController(t)
			st := newEgressPolicyTestState()
			if err := preparePolicy(&st.persistedState, false); err != nil {
				t.Fatal(err)
			}
			st.policyPending = true
			c.states[st.SandboxID] = st
			vs := c.cubevsAdapter.(*fakeCubeVSAdapter)
			var reads, puts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/admin/v1/ready" {
					return
				}
				switch r.Method {
				case http.MethodPut:
					if puts.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
				case http.MethodGet:
					reads.Add(1)
					if n := puts.Load(); n == 0 || (n == 1 && !committed) {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(cubeegress.PolicyStatus{
						PolicyVersion:  cubeegress.PolicyVersion{PolicyID: st.SandboxID, Revision: st.PolicyRevision, Digest: st.PolicyDigest},
						StreamPolicyID: st.SandboxID, StreamRevision: st.PolicyRevision, StreamDigest: st.PolicyDigest,
					})
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer server.Close()
			c.cubeEgressAdapter = cubeegress.New(server.URL, time.Second)
			c.reconcilePolicies(context.Background(), false)
			if reads.Load() != 2 || puts.Load() != 1 || st.policyPending == committed {
				t.Fatalf("after 503: reads=%d puts=%d pending=%t", reads.Load(), puts.Load(), st.policyPending)
			}
			if !committed {
				if len(vs.updatedPolicies) != 0 {
					t.Fatal("TAP restored without confirmation")
				}
				c.reconcilePolicies(context.Background(), false)
				if reads.Load() != 4 || puts.Load() != 2 {
					t.Fatalf("retry: reads=%d puts=%d", reads.Load(), puts.Load())
				}
			}
			if st.policyPending || len(vs.updatedPolicies) != 1 {
				t.Fatal("expected one TAP restore after confirmed delivery")
			}
		})
	}
}

func TestPartialPolicyRestoresCommittedGrantsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	const id = "partial"
	if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: id, CubeNetworkConfig: &CubeNetworkConfig{
		AllowOut: []string{"before.example"}, DenyOut: []string{"0.0.0.0/0"},
	}}); err != nil {
		t.Fatal(err)
	}
	state := c.states[id]
	c.tapAdapter.Close(state.tap.File)
	initial, digest := state.PolicyRevision, state.PolicyDigest
	if initial == 0 || len(digest) != 64 {
		t.Fatalf("missing initial policy version: %d %q", initial, digest)
	}
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	proxy.partial = true
	req := &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: &CubeNetworkConfig{
		AllowOut: []string{"after.example", "203.0.113.1:443:tcp"}, DenyOut: []string{"0.0.0.0/0"},
	}}
	if err := c.UpdateNetworkPolicy(ctx, req); err == nil {
		t.Fatal("HTTP-only delivery was treated as successful")
	}
	// Initial creation plus three attempts each for replacement and recovery.
	if proxy.putCalls != 7 || !state.policyPending || len(c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies) != 0 {
		t.Fatal("retries not bounded or steering changed before stream confirmation")
	}
	saved, err := c.store.Load(id, StateFileSuccess)
	if err != nil || saved.PolicyRevision != initial+2 || saved.PolicyDigest != digest || proxy.status.Digest != digest ||
		!slices.Equal(saved.CubeNetworkConfig.AllowOut, []string{"before.example"}) {
		t.Fatalf("failed update replaced the recovery policy: %+v %v", saved, err)
	}
	if dump, err := c.DumpEgressPolicies(ctx); err != nil || dump[state.SandboxIP]["revision"] != saved.PolicyRevision {
		t.Fatalf("pending compensation must remain available to bootstrap: %v", err)
	}
	restarted := newRecoverTestController(t)
	restarted.store, restarted.cubeEgressAdapter = c.store, proxy
	restarted.tapAdapter.(*fakeTapDeviceAdapter).listResult = map[string]*tapDevice{saved.TapName: recoverTap(saved)}
	if err := restarted.recover(); err != nil {
		t.Fatal(err)
	}
	vs := restarted.cubevsAdapter.(*fakeCubeVSAdapter)
	if proxy.putCalls != 7 {
		t.Fatal("startup waited for the proxy before bootstrap")
	}
	assertBootstrapDeny(t, vs) // metadata was missing on restart
	vs.updatedPolicies = nil
	dump, err := restarted.DumpEgressPolicies(ctx)
	body := dump[saved.SandboxIP]
	if err != nil || body["digest"] != saved.PolicyDigest || body["revision"] != saved.PolicyRevision || body["policy_id"] != id {
		t.Fatalf("dump did not publish pending version: %v %v", body, err)
	}
	// A background PUT must read back both replicas, but not retry in place.
	gets := proxy.getCalls
	restarted.reconcilePolicies(ctx, false)
	if proxy.putCalls != 8 || proxy.getCalls != gets+2 || !restarted.states[id].policyPending || len(vs.updatedPolicies) != 0 {
		t.Fatal("partial background delivery retried or exposed an unconfirmed TAP")
	}
	proxy.partial = false
	vs.updateTAPPolicyErr = errors.New("map unavailable")
	restarted.reconcilePolicies(ctx, false)
	if proxy.putCalls != 9 || proxy.status.StreamDigest != saved.PolicyDigest || !restarted.states[id].policyPending {
		t.Fatal("failed CubeVS replay was not kept pending")
	}
	vs.updateTAPPolicyErr = nil
	restarted.reconcilePolicies(ctx, false)
	if proxy.putCalls != 9 || len(vs.updatedPolicies) != 2 || restarted.states[id].policyPending {
		t.Fatal("retry should only repair CubeVS after the proxy confirms")
	}
	if err := restarted.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: saved.CubeNetworkConfig}); err != nil {
		t.Fatal(err)
	}
	if proxy.putCalls != 9 || len(vs.updatedPolicies) != 2 || restarted.states[id].PolicyRevision != saved.PolicyRevision {
		t.Fatal("identical request changed the proxy revision or TAP generation")
	}
	proxy.status = cubeegress.PolicyStatus{}
	restarted.reconcilePolicies(ctx, true)
	if proxy.putCalls != 10 || proxy.status.Revision != saved.PolicyRevision || proxy.status.StreamDigest != saved.PolicyDigest {
		t.Fatal("periodic audit failed to repair a lost proxy policy")
	}
	if err := restarted.UpdateNetworkPolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	if proxy.status.Revision != saved.PolicyRevision+1 || proxy.status.StreamDigest == digest ||
		!reflect.DeepEqual(restarted.states[id].CubeNetworkConfig, req.CubeNetworkConfig) {
		t.Fatal("explicit retry did not commit the new policy")
	}
}

func TestFailedTAPUpdateRetiresFirstProxyPolicy(t *testing.T) {
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	c.cfg.OperatorAllowOut = []string{"10.20.0.5:443:tcp"}
	old := &CubeNetworkConfig{AllowOut: []string{"192.0.2.1"}, DenyOut: []string{"0.0.0.0/0"}}
	const id = "first-proxy"
	if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: id, CubeNetworkConfig: old}); err != nil {
		t.Fatal(err)
	}
	state := c.states[id]
	c.tapAdapter.Close(state.tap.File)
	initial := state.PolicyRevision
	vs := c.cubevsAdapter.(*fakeCubeVSAdapter)
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	vs.updateTAPPolicyErr = errors.New("map unavailable")
	proxy.deleteErr = errors.New("cleanup unavailable")
	err := c.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: &CubeNetworkConfig{
		AllowOut: []string{"after.example"}, DenyOut: []string{"0.0.0.0/0"},
	}})
	if !errors.Is(err, vs.updateTAPPolicyErr) || !errors.Is(err, proxy.deleteErr) ||
		proxy.status.StreamRevision != initial+1 || proxy.lastDelete.Revision != initial+2 {
		t.Fatalf("expected a failed TAP write followed by a fenced delete: %v", err)
	}
	saved, err := c.store.Load(id, StateFileSuccess)
	if err != nil || !saved.EgressDelete || saved.PolicyRevision != initial+2 || !reflect.DeepEqual(saved.CubeNetworkConfig, old) {
		t.Fatalf("lost committed IP-only policy or cleanup intent: %+v %v", saved, err)
	}
	restarted := newRecoverTestController(t)
	// Recovery of an interrupted update is not a fresh policy installation.
	restarted.cfg.OperatorAllowOut = []string{"10.20.0.0/24"}
	restarted.store, restarted.cubeEgressAdapter = c.store, proxy
	restarted.tapAdapter.(*fakeTapDeviceAdapter).listResult = map[string]*tapDevice{saved.TapName: recoverTap(saved)}
	if err := restarted.recover(); err != nil {
		t.Fatal(err)
	}
	if dump, err := restarted.DumpEgressPolicies(ctx); err != nil || len(dump) != 0 {
		t.Fatalf("bootstrap exposed the failed candidate: %v %v", dump, err)
	}
	proxy.deleteErr = nil
	proxy.readyErr = context.DeadlineExceeded
	restarted.reconcilePolicies(ctx, false)
	if proxy.readyCalls != 1 || proxy.deleteCalls != 1 || !restarted.states[id].EgressDelete || !restarted.states[id].policyPending {
		t.Fatal("readiness timeout must defer deletion and keep the IP-only TAP pending")
	}
	proxy.readyErr = nil
	restarted.reconcilePolicies(ctx, false)
	saved, err = c.store.Load(id, StateFileSuccess)
	if err != nil || saved.EgressDelete || restarted.states[id].policyPending || proxy.status != (cubeegress.PolicyStatus{}) {
		t.Fatalf("recovery failed to remove the uncommitted proxy policy: %v", err)
	}
	updates := restarted.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies
	want := []string{"192.0.2.1", "10.20.0.5:443:tcp"}
	if len(updates) != 2 || updates[1].opts.AllowOut == nil || !slices.Equal(*updates[1].opts.AllowOut, want) {
		t.Fatalf("expected temporary deny followed by original IP grants: %v", updates)
	}
}

func TestPolicyConflictsNeverDowngradeEitherReplica(t *testing.T) {
	state := newEgressPolicyTestState()
	state.PolicyRevision = 5
	for _, status := range []cubeegress.PolicyStatus{
		{PolicyVersion: cubeegress.PolicyVersion{PolicyID: state.SandboxID, Revision: 6}},
		{StreamPolicyID: state.SandboxID, StreamRevision: 6},
		{StreamPolicyID: state.SandboxID, StreamRevision: 5, StreamDigest: "wrong"},
		{PolicyVersion: cubeegress.PolicyVersion{PolicyID: "another-instance", Revision: 1}},
	} {
		adapter := &fakeCubeEgressAdapter{configured: true, status: status}
		c := &NetworkController{cubeEgressAdapter: adapter}
		err := c.pushEgressForState(context.Background(), state)
		if !cubeegress.IsPermanent(err) || adapter.putCalls != 0 {
			t.Fatalf("wrote over conflicting policy: %+v, error=%v", status, err)
		}
	}
}

func TestRecoverDropsOnlyLegacyDomainL4Targets(t *testing.T) {
	ctx := context.Background()
	c := newRecoverTestController(t)
	st := recoverState("upgrade", "10.30.0.7", 7, nil)
	st.CubeNetworkConfig = &CubeNetworkConfig{
		DenyOut: []string{"0.0.0.0/0"},
		AllowOut: []string{
			"bad.example:53:udp", "192.0.2.2:53:udp", "203.0.113.3/32:443:tcp",
			"valid.example:8443:https", "*.bad.example:123:TCP", "198.51.100.0/24",
			"old.example:icmp", "*.bad.example:ICMP", "192.0.2.2:icmp",
		},
	}
	if err := preparePolicy(st, false); err == nil {
		t.Fatal("new policy accepted deprecated domain grants")
	}
	writeStateAs(t, c.store, st, StateFileSuccess)
	c.tapAdapter.(*fakeTapDeviceAdapter).listResult = map[string]*tapDevice{st.TapName: recoverTap(st)}
	vs := c.cubevsAdapter.(*fakeCubeVSAdapter)
	vs.getTAPDeviceByIndex = map[uint32]*cubevs.TAPDevice{
		uint32(st.TapIfIndex): {ID: st.SandboxID, IP: net.ParseIP(st.SandboxIP).To4(), Ifindex: st.TapIfIndex},
	}
	if err := c.recover(); err != nil {
		t.Fatal(err)
	}
	assertBootstrapDeny(t, vs) // pre-versioned TAP may contain learned rows
	dump, err := c.DumpEgressPolicies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	body := dump[st.SandboxIP]
	if len(body["allow_out_domains"].([]cubeegress.DomainGrant)) != 1 || len(body["allow_out_ips"].([]cubeegress.IPGrant)) != 2 {
		t.Fatalf("lost valid grants or kept legacy domain grants: %v", body)
	}
	c.reconcilePolicies(ctx, false)
	updates := vs.updatedPolicies[1:]
	if len(updates) != 1 || updates[0].opts.AllowOut == nil || !slices.Equal(*updates[0].opts.AllowOut,
		[]string{"192.0.2.2:53:udp", "203.0.113.3/32:443:tcp", "198.51.100.0/24", "192.0.2.2:icmp"}) {
		t.Fatalf("incorrect recovered static policy: %+v", updates)
	}
	if ports := updates[0].opts.L7SteerPorts; ports == nil || len(*ports) != 1 || (*ports)[0].Port != 8443 {
		t.Fatalf("incorrect recovered steering: %v", ports)
	}
	saved, err := c.store.Load(st.SandboxID, StateFileSuccess)
	if err != nil || saved.PolicyRevision == 0 || saved.PolicyDigest != body["digest"] || len(saved.CubeNetworkConfig.AllowOut) != 5 {
		t.Fatalf("migration was not durable: %+v, %v", saved, err)
	}
}

func TestIncompatiblePolicyIsolatedDuringRecovery(t *testing.T) {
	ctx := context.Background()
	c := newRecoverTestController(t)
	c.cfg.OperatorAllowOut = []string{"10.20.0.5:443:tcp"}
	bad := recoverState("conflict", "10.30.0.7", 7, nil)
	good := recoverState("good", "10.30.0.8", 8, nil)
	port := 8443
	bad.CubeNetworkConfig = &CubeNetworkConfig{Rules: []*EgressRule{
		{Name: "a", Match: &EgressRuleMatch{Host: stringPtr("a.example"), Scheme: stringPtr("http"), Port: &port}},
		{Name: "b", Match: &EgressRuleMatch{Host: stringPtr("b.example"), Scheme: stringPtr("https"), Port: &port}},
	}}
	good.CubeNetworkConfig = &CubeNetworkConfig{
		DenyOut: []string{"0.0.0.0/0"},
		Rules: []*EgressRule{{Name: "ok", Match: &EgressRuleMatch{
			Host: stringPtr("api.example:8443"), Scheme: stringPtr("https"), Port: &port,
		}, Action: &EgressRuleAction{Allow: true}}},
	}
	taps := c.tapAdapter.(*fakeTapDeviceAdapter).listResult
	for _, st := range []*persistedState{bad, good} {
		writeStateAs(t, c.store, st, StateFileSuccess)
		taps[st.TapName] = recoverTap(st)
	}
	if err := c.recover(); err != nil {
		t.Fatal(err)
	}
	dump, err := c.DumpEgressPolicies(ctx)
	if err != nil || len(dump) != 1 || dump[good.SandboxIP] == nil {
		t.Fatalf("expected only the compatible policy in bootstrap: count=%d err=%v", len(dump), err)
	}
	rules := dump[good.SandboxIP]["rules"].([]map[string]any)
	if rules[0]["match"].(map[string]any)["host"] != "api.example" {
		t.Fatal("bootstrap did not normalize the Host authority")
	}
	// The fake proxy tracks one status; reconcile the two sandboxes in order.
	for _, st := range []*persistedState{bad, good} {
		if err := c.reconcilePolicy(ctx, c.states[st.SandboxID]); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := c.store.Load(bad.SandboxID, StateFileSuccess)
	deny := &CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}}
	if err != nil || !reflect.DeepEqual(saved.QuarantinedPolicy, bad.CubeNetworkConfig) ||
		!reflect.DeepEqual(saved.effectivePolicy(), deny) || saved.EgressDelete {
		t.Fatalf("expected durable quarantine after stale policy removal: %v", err)
	}
	restarted := newRecoverTestController(t)
	restarted.store = c.store
	restarted.cfg.OperatorAllowOut = c.cfg.OperatorAllowOut
	restarted.tapAdapter.(*fakeTapDeviceAdapter).listResult = taps
	if err := restarted.recover(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restarted.states[bad.SandboxID].effectivePolicy(), deny) {
		t.Fatal("restart restored the incompatible grants")
	}
	if err := restarted.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{
		SandboxID: bad.SandboxID, CubeNetworkConfig: good.CubeNetworkConfig,
	}); err != nil {
		t.Fatal(err)
	}
	fixed, err := c.store.Load(bad.SandboxID, StateFileSuccess)
	if err != nil || fixed.QuarantinedPolicy != nil || fixed.PolicyDigest == "" || fixed.PolicyRevision <= saved.PolicyRevision {
		t.Fatalf("valid replacement did not retire quarantine: %v", err)
	}
}

func TestQuarantinedLegacyIPPolicyNeedsNoProxy(t *testing.T) {
	c := newRecoverTestController(t)
	c.cubeEgressAdapter = nil
	st := recoverState("ip-only", "10.30.0.7", 7, nil)
	st.CubeNetworkConfig = &CubeNetworkConfig{AllowOut: []string{"0.0.0.0/32"}}
	writeStateAs(t, c.store, st, StateFileSuccess)
	c.tapAdapter.(*fakeTapDeviceAdapter).listResult[st.TapName] = recoverTap(st)
	if err := c.recover(); err != nil {
		t.Fatal(err)
	}
	assertBootstrapDeny(t, c.cubevsAdapter.(*fakeCubeVSAdapter))
	state := c.states[st.SandboxID]
	if state.QuarantinedPolicy == nil || state.EgressDelete || state.policyPending {
		t.Fatal("legacy IP-only isolation left a proxy cleanup pending")
	}
	cfg := &CubeNetworkConfig{AllowOut: []string{"192.0.2.1"}}
	if err := c.UpdateNetworkPolicy(context.Background(), &UpdateNetworkPolicyRequest{
		SandboxID: st.SandboxID, CubeNetworkConfig: cfg,
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := c.store.Load(st.SandboxID, StateFileSuccess)
	if err != nil || saved.QuarantinedPolicy != nil || !reflect.DeepEqual(saved.CubeNetworkConfig, cfg) {
		t.Fatalf("replacement did not retire IP-only quarantine: %+v, %v", saved, err)
	}
}

func TestRuleIdentitiesRejectAndQuarantineWholePolicy(t *testing.T) {
	port := 8443
	for _, tc := range []struct {
		name  string
		match EgressRuleMatch
		want  string
	}{
		{"IP without scheme", EgressRuleMatch{Host: stringPtr("192.0.2.1")}, "scheme=http"},
		{"IP HTTPS", EgressRuleMatch{Host: stringPtr("192.0.2.1"), Scheme: stringPtr("HTTPS")}, "scheme=http"},
		{"CIDR without scheme", EgressRuleMatch{Host: stringPtr("192.0.2.1/32")}, "scheme=http"},
		{"IP authority", EgressRuleMatch{Host: stringPtr("192.0.2.1:443"), Scheme: stringPtr("https")}, "scheme=http"},
		{"CIDR authority", EgressRuleMatch{Host: stringPtr("192.0.2.1/32:8443"), Scheme: stringPtr("https"), Port: &port}, "scheme=http"},
		{"wildcard SNI and IP Host", EgressRuleMatch{SNI: stringPtr("*"), Host: stringPtr("192.0.2.1")}, "scheme=http"},
		{"IP SNI", EgressRuleMatch{SNI: stringPtr("192.0.2.1")}, "match.sni"},
		{"CIDR SNI", EgressRuleMatch{SNI: stringPtr("192.0.2.1/32"), Scheme: stringPtr("https")}, "match.sni"},
		{"wildcard Host and IP SNI", EgressRuleMatch{Host: stringPtr("*"), SNI: stringPtr("192.0.2.1")}, "match.sni"},
		{"HTTP domain SNI", EgressRuleMatch{Scheme: stringPtr("HTTP"), SNI: stringPtr("api.example")}, "match.sni"},
		{"HTTP wildcard SNI", EgressRuleMatch{Scheme: stringPtr("http"), SNI: stringPtr("*.example")}, "match.sni"},
		{"HTTP catch-all SNI", EgressRuleMatch{Scheme: stringPtr("http"), SNI: stringPtr("*")}, "match.sni"},
		{"invalid IPv4", EgressRuleMatch{Host: stringPtr("999.999.999.999"), Scheme: stringPtr("http")}, "match.host"},
		{"numeric Host", EgressRuleMatch{Host: stringPtr("1.2.3")}, "match.host"},
		{"wildcard IP SNI", EgressRuleMatch{SNI: stringPtr("*.1.2.3.4")}, "match.sni"},
		{"subnet", EgressRuleMatch{Host: stringPtr("10.1.2.3/8"), Scheme: stringPtr("http")}, "match.host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecoverTestController(t)
			st := recoverState("legacy", "10.30.0.7", 7, nil)
			st.PolicyRevision, st.PolicyDigest = 3, "old"
			st.OperatorAllowOut = []string{"10.20.0.5:443:tcp"}
			st.CubeNetworkConfig = &CubeNetworkConfig{
				DenyOut:  []string{"0.0.0.0/0"},
				AllowOut: []string{"203.0.113.5:443:tcp"},
				Rules: []*EgressRule{
					{Name: "valid", Match: &EgressRuleMatch{Host: stringPtr("valid.example")}},
					{Name: "invalid", Match: &tc.match},
				},
			}
			err := preparePolicy(st, false)
			if err == nil || !strings.Contains(err.Error(), `network.rules[1] "invalid"`) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected invalid rule error containing %q, got %v", tc.want, err)
			}
			writeStateAs(t, c.store, st, StateFileSuccess)
			c.tapAdapter.(*fakeTapDeviceAdapter).listResult[st.TapName] = recoverTap(st)
			if err := c.recover(); err != nil {
				t.Fatal(err)
			}
			assertBootstrapDeny(t, c.cubevsAdapter.(*fakeCubeVSAdapter))
			if dump, err := c.DumpEgressPolicies(context.Background()); err != nil || len(dump) != 0 {
				t.Fatalf("quarantined rules reached bootstrap: %v %v", dump, err)
			}
			saved, err := c.store.Load(st.SandboxID, StateFileSuccess)
			deny := &CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}}
			if err != nil || !reflect.DeepEqual(saved.QuarantinedPolicy, st.CubeNetworkConfig) ||
				!reflect.DeepEqual(saved.effectivePolicy(), deny) || !saved.EgressDelete ||
				saved.PolicyRevision != 4 || saved.PolicyDigest != "" {
				t.Fatalf("expected whole-policy quarantine and fenced proxy removal: %+v %v", saved, err)
			}
		})
	}
}

func TestPreflightAllowsDefaultSNIDomainsAndHostlessRules(t *testing.T) {
	st := &persistedState{CubeNetworkConfig: &CubeNetworkConfig{
		DenyOut:  []string{"0.0.0.0/0"},
		AllowOut: []string{"192.0.2.1", "192.0.2.2/32:443:tcp"},
		Rules: []*EgressRule{
			{Name: "domain", Match: &EgressRuleMatch{SNI: stringPtr("api.example")}},
			{Name: "wildcard", Match: &EgressRuleMatch{SNI: stringPtr("*.example")}},
			{Name: "all-sni", Match: &EgressRuleMatch{SNI: stringPtr("*")}},
			{Name: "path", Match: &EgressRuleMatch{Path: stringPtr("/path"), Scheme: stringPtr("http")}},
			{Name: "all"},
		},
	}}
	if err := preparePolicy(st, false); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyPreflightRejectsBeforeSideEffects(t *testing.T) {
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	st := registerActiveSandbox(t, c, "existing", &CubeNetworkConfig{
		AllowOut: []string{"before.example"}, DenyOut: []string{"0.0.0.0/0"},
	}, nil)
	before, err := c.store.Load(st.SandboxID, StateFileSuccess)
	if err != nil {
		t.Fatal(err)
	}
	// The additional HTTP sentinel, not the raw input count, exceeds capacity.
	targets := []string{"api.example:80:http"}
	for i := range 8192 {
		targets = append(targets, fmt.Sprintf("198.51.%d.%d", i/256, i%256))
	}
	port := 8443
	for _, tc := range []struct {
		want string
		cfg  CubeNetworkConfig
	}{
		{"8192", CubeNetworkConfig{AllowOut: targets}},
		{"duplicate", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a"}, {Name: "a"}}}},
		{"audit", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a", Action: &EgressRuleAction{Audit: stringPtr("invalid")}}}}},
		{"scheme=http", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a", Match: &EgressRuleMatch{Host: stringPtr("192.0.2.1")}}}}},
		{"match.sni", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a", Match: &EgressRuleMatch{SNI: stringPtr("192.0.2.1/32")}}}}},
		{"match.sni", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a", Match: &EgressRuleMatch{SNI: stringPtr("*"), Scheme: stringPtr("HTTP")}}}}},
		{"host port", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a", Match: &EgressRuleMatch{
			Host: stringPtr("api.example:443"), Scheme: stringPtr("https"), Port: &port,
		}}}}},
		{"body limit", CubeNetworkConfig{Rules: []*EgressRule{{Name: "a", Match: &EgressRuleMatch{
			Path: stringPtr(strings.Repeat("x", maxProxyPolicyBytes)),
		}}}}},
	} {
		tc.cfg.DenyOut = []string{"0.0.0.0/0"}
		err := c.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: st.SandboxID, CubeNetworkConfig: &tc.cfg})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected %q failure, got %v", tc.want, err)
		}
		after, err := c.store.Load(st.SandboxID, StateFileSuccess)
		if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(before, &st.persistedState) || st.policyPending {
			t.Fatalf("%s: rejected update changed durable or live intent: %v", tc.want, err)
		}
	}
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	if proxy.putCalls != 0 || proxy.deleteCalls != 0 || len(c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies) != 0 {
		t.Fatal("rejected update reached a data plane")
	}
}

type tapPolicyHook struct {
	CubeVSAdapter
	beforeUpdate func()
}

func (h tapPolicyHook) UpdateTAPPolicy(ifindex uint32, opts cubevs.MVMOptions) error {
	h.beforeUpdate()
	return h.CubeVSAdapter.UpdateTAPPolicy(ifindex, opts)
}

func TestBootstrapCannotPruneUnpublishedPolicy(t *testing.T) {
	ctx := context.Background()
	cfg := &CubeNetworkConfig{AllowOut: []string{"api.example"}, DenyOut: []string{"0.0.0.0/0"}}
	for _, op := range []string{"create", "first-proxy", "replace"} {
		t.Run(op, func(t *testing.T) {
			c := newCreateTestController(t, nil)
			proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
			checked := false
			check := func() {
				// A hot reload retains the shared dictionaries. An empty or stale
				// successful dump here would undo the already confirmed write.
				if proxy.status.StreamDigest == "" || proxy.status.StreamDigest != proxy.status.Digest {
					t.Fatal("expected both replicas to have confirmed the candidate")
				}
				if dump, err := c.DumpEgressPolicies(ctx); !errors.Is(err, ErrEgressPublishing) || dump != nil {
					t.Fatalf("bootstrap must retry while the policy is unpublished: %v, %v", dump, err)
				}
				checked = true
			}
			if op == "create" {
				c.createStepHook = func(step string) {
					if step == "pre_success" {
						check()
					}
				}
				if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: op, CubeNetworkConfig: cfg}); err != nil {
					t.Fatal(err)
				}
				c.tapAdapter.Close(c.states[op].tap.File)
			} else {
				old := &CubeNetworkConfig{AllowOut: []string{"192.0.2.1"}}
				if op == "replace" {
					old = &CubeNetworkConfig{AllowOut: []string{"old.example"}, DenyOut: []string{"0.0.0.0/0"}}
				}
				registerActiveSandbox(t, c, op, old, nil)
				c.cubevsAdapter = tapPolicyHook{c.cubevsAdapter, check}
				if err := c.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: op, CubeNetworkConfig: cfg}); err != nil {
					t.Fatal(err)
				}
			}
			dump, err := c.DumpEgressPolicies(ctx)
			if !checked || err != nil || dump[c.states[op].SandboxIP]["digest"] != proxy.status.Digest {
				t.Fatalf("committed policy not visible on retry: %v, %v", dump, err)
			}
		})
	}
}

func TestEgressClearExcludesRetiringPolicyFromBootstrap(t *testing.T) {
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	state := registerActiveSandbox(t, c, "clear", &CubeNetworkConfig{
		AllowOut: []string{"api.example.com"}, DenyOut: []string{"0.0.0.0/0"},
	}, nil)
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	checked := false
	c.cubevsAdapter = tapPolicyHook{c.cubevsAdapter, func() {
		// Simulate a cold proxy restart between DELETE and local commit.
		dump, err := c.DumpEgressPolicies(ctx)
		if err != nil || proxy.verifyCalls != 1 || dump[state.SandboxIP] != nil {
			t.Fatalf("bootstrap could reinstall a deleted policy: %v, %v", dump, err)
		}
		checked = true
	}}
	if err := c.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: state.SandboxID}); err != nil {
		t.Fatal(err)
	}
	if !checked || state.EgressDelete || state.policyPending {
		t.Fatal("clear did not finish after proxy confirmation")
	}
}

func TestPolicyCommitOnTmpfsAcrossRestart(t *testing.T) {
	t.Setenv("TMPDIR", "/dev/shm")
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	if !c.store.noSync {
		t.Fatal("expected a tmpfs state store")
	}
	const id = "restore"
	old := &CubeNetworkConfig{AllowOut: []string{"old.example"}, DenyOut: []string{"0.0.0.0/0"}}
	if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: id, CubeNetworkConfig: old}); err != nil {
		t.Fatal(err)
	}
	state := c.states[id]
	c.tapAdapter.Close(state.tap.File)
	initial, digest := state.PolicyRevision, state.PolicyDigest
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	req := &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: &CubeNetworkConfig{
		AllowOut: []string{"new.example"}, DenyOut: []string{"0.0.0.0/0"},
	}}
	path, err := c.store.path(id, StateFileSuccess)
	if err != nil {
		t.Fatal(err)
	}
	vs := c.cubevsAdapter
	c.cubevsAdapter = tapPolicyHook{vs, func() {
		c.cubevsAdapter = vs
		// Block the candidate write after the recovery revision is reserved.
		if err := os.Mkdir(path+".new", 0o700); err != nil {
			t.Fatal(err)
		}
	}}
	if err := c.UpdateNetworkPolicy(ctx, req); err == nil || state.policyPending {
		t.Fatalf("expected failed commit and completed rollback without another write: %v", err)
	}
	saved, err := c.store.Load(id, StateFileSuccess)
	if err != nil || saved.PolicyRevision != initial+2 || saved.PolicyDigest != digest ||
		!reflect.DeepEqual(saved.CubeNetworkConfig, old) || proxy.status.Revision != initial+2 ||
		proxy.status.StreamRevision != initial+2 || proxy.status.Digest != digest || proxy.status.StreamDigest != digest {
		t.Fatalf("success record and both replicas must retain the recovery policy: %+v, %+v, %v", saved, proxy.status, err)
	}
	// Restart before any maintenance pass with the same live proxy replicas.
	restarted := restartPolicyController(t, c, saved)
	restarted.cubeEgressAdapter = proxy
	if dump, err := restarted.DumpEgressPolicies(ctx); err != nil || dump[state.SandboxIP]["digest"] != digest {
		t.Fatalf("restart exposed the failed candidate: %v, %v", dump, err)
	}
	if err := os.Remove(path + ".new"); err != nil {
		t.Fatal(err)
	}
	if err := restarted.UpdateNetworkPolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	committed := restartPolicyController(t, restarted, saved).states[id]
	if committed.PolicyRevision != initial+3 || committed.PolicyDigest != proxy.status.StreamDigest ||
		!reflect.DeepEqual(committed.CubeNetworkConfig, req.CubeNetworkConfig) {
		t.Fatalf("restart after rename did not recover the committed replacement: %+v", committed)
	}
}

func restartPolicyController(t *testing.T, c *NetworkController, state *persistedState) *NetworkController {
	t.Helper()
	restarted := newRecoverTestController(t)
	restarted.store = c.store
	restarted.tapAdapter.(*fakeTapDeviceAdapter).listResult = map[string]*tapDevice{state.TapName: recoverTap(state)}
	if err := restarted.recover(); err != nil {
		t.Fatal(err)
	}
	return restarted
}

func TestInterruptedEgressClearRestoresPreviousPolicy(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("httpDeleted=%t", partial), func(t *testing.T) {
			testInterruptedEgressClear(t, partial)
		})
	}
}

func testInterruptedEgressClear(t *testing.T, partial bool) {
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	state := registerActiveSandbox(t, c, "clear", &CubeNetworkConfig{
		AllowOut: []string{"api.example.com"}, DenyOut: []string{"0.0.0.0/0"},
	}, nil)
	state.PolicyRevision = 7
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	if err := preparePolicy(&state.persistedState, false); err != nil {
		t.Fatal(err)
	}
	if err := c.pushEgressForState(ctx, state); err != nil {
		t.Fatal(err)
	}
	proxy.httpDeleted = partial
	proxy.deleteErr = errors.New("unavailable")
	if err := c.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: state.SandboxID}); err == nil {
		t.Fatal("delete failed, wanted update error")
	}
	saved, err := c.store.Load(state.SandboxID, StateFileSuccess)
	if err != nil || saved.EgressDelete || saved.PolicyRevision != 9 || proxy.lastDelete.Revision != 8 ||
		proxy.status.Revision != 9 || proxy.status.StreamRevision != 9 || proxy.status.Digest != saved.PolicyDigest ||
		proxy.status.StreamDigest != saved.PolicyDigest || state.policyPending || !slices.Equal(saved.CubeNetworkConfig.AllowOut, []string{"api.example.com"}) {
		t.Fatalf("failed to restore the previous grants: %+v %v", saved, err)
	}
	if dump, err := c.DumpEgressPolicies(ctx); err != nil || dump[state.SandboxIP]["digest"] != saved.PolicyDigest {
		t.Fatalf("rollback did not restore the bootstrap policy: %v, %v", dump, err)
	}
	proxy.deleteErr = nil
	c.reconcilePolicies(ctx, true)
	if proxy.deleteCalls != 1 || proxy.status.StreamDigest != saved.PolicyDigest {
		t.Fatal("audit retried a failed clear")
	}
}

func TestRecoveryUpgradesStaleDigestOnlyOnce(t *testing.T) {
	for _, domain := range []bool{false, true} {
		c := newCreateTestController(t, nil)
		cfg := &CubeNetworkConfig{AllowOut: []string{"192.0.2.1"}}
		if domain {
			cfg = &CubeNetworkConfig{AllowOut: []string{"api.example"}, DenyOut: []string{"0.0.0.0/0"}}
		}
		state := registerActiveSandbox(t, c, "upgrade", cfg, nil)
		state.PolicyRevision, state.PolicyDigest = 7, strings.Repeat("a", 64)
		if err := c.store.RewriteSuccess(&state.persistedState); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			restartPolicyController(t, c, &state.persistedState)
			saved, err := c.store.Load(state.SandboxID, StateFileSuccess)
			if err != nil || saved.PolicyRevision != 8 || saved.PolicyDigest == state.PolicyDigest ||
				(saved.PolicyDigest != "") != domain || saved.EgressDelete == domain {
				t.Fatalf("domain=%t restart=%d: unexpected recovered policy: %+v, %v", domain, i+1, saved, err)
			}
		}
	}
}

func TestSandboxIPFallbackUsesEffectiveDenyOut(t *testing.T) {
	cfg := &CubeNetworkConfig{
		Rules:   []*EgressRule{{Name: "inspect", Match: &EgressRuleMatch{Host: stringPtr("api.example")}}},
		DenyOut: []string{"203.0.113.7", "198.51.100.7/24", "10.0.0.0/8"},
	}
	denied := false
	for _, allowInternet := range []*bool{nil, &denied} {
		cfg.AllowInternetAccess = allowInternet
		in, err := toEgressInput(cfg)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"203.0.113.7/32", "198.51.100.0/24"}
		if allowInternet != nil {
			want = []string{"0.0.0.0/0"}
		}
		want = append(want, "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16")
		if !slices.Equal(in.DenyOutIPs, want) {
			t.Fatalf("effective deny_out_ips = %v, want %v", in.DenyOutIPs, want)
		}
	}
}

func TestDenyOnlyChangeUpdatesBothReplicasAndBootstrap(t *testing.T) {
	ctx := context.Background()
	c := newCreateTestController(t, nil)
	const id = "ip-fallback"
	cfg := &CubeNetworkConfig{Rules: []*EgressRule{{Name: "api", Match: &EgressRuleMatch{SNI: stringPtr("api.example")}}}}
	if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: id, CubeNetworkConfig: cfg}); err != nil {
		t.Fatal(err)
	}
	state := c.states[id]
	c.tapAdapter.Close(state.tap.File)
	proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter)
	before := proxy.status.PolicyVersion
	next := cloneCubeNetworkConfig(cfg)
	next.DenyOut = []string{"203.0.113.0/24"}
	req := &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: next}
	if err := c.UpdateNetworkPolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	after := proxy.status.PolicyVersion
	if after.Revision != before.Revision+1 || after.Digest == before.Digest || proxy.status.StreamDigest != after.Digest {
		t.Fatalf("deny-only change not propagated: before=%+v after=%+v", before, proxy.status)
	}
	dump, err := c.DumpEgressPolicies(ctx)
	body := dump[state.SandboxIP]
	if err != nil || body["digest"] != after.Digest || !slices.Contains(body["deny_out_ips"].([]string), next.DenyOut[0]) {
		t.Fatalf("bootstrap lost sandbox deny: %v %v", body, err)
	}
	// A failed removal must restore the previous deny on both proxy paths.
	vs := c.cubevsAdapter.(*fakeCubeVSAdapter)
	vs.updateTAPPolicyErr = errors.New("TAP unavailable")
	req.CubeNetworkConfig = cfg
	if err := c.UpdateNetworkPolicy(ctx, req); !errors.Is(err, vs.updateTAPPolicyErr) {
		t.Fatalf("failed removal: %v", err)
	}
	if proxy.status.Digest != after.Digest || proxy.status.StreamDigest != after.Digest || !slices.Equal(state.CubeNetworkConfig.DenyOut, next.DenyOut) {
		t.Fatalf("failed removal lost committed deny: %+v", proxy.status)
	}
}

func TestWireArraysRuleOrderDigestAndConditionalDelete(t *testing.T) {
	input := &cubeegress.PolicyInput{Revision: 42}
	raw, err := cubeegress.RenderEgressPolicy("sb", input)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		t.Fatalf("render: %s, %v", raw, err)
	}
	for _, k := range []string{"rules", "allow_out_ips", "allow_out_domains", "deny_out_ips"} {
		if string(fields[k]) != "[]" {
			t.Errorf("%s was not an empty array: %s", k, raw)
		}
	}
	cfg := &CubeNetworkConfig{AllowOut: []string{"example.com"}, Rules: []*EgressRule{
		{Name: "z-deny", Match: &EgressRuleMatch{Host: stringPtr("example.com")}},
		{Name: "a-allow", Action: &EgressRuleAction{Allow: true}},
	}}
	in, err := toEgressInput(cfg)
	if err != nil || len(in.Rules) != 2 || in.Rules[0].Name != "z-deny" || in.Rules[1].Name != "a-allow" {
		t.Fatalf("ordered rules changed: %v %v", in, err)
	}
	version := in.Version("sb")
	in.Revision = 3
	if in.Version("sb").Digest != version.Digest {
		t.Fatal("content digest should not depend on revision")
	}
	slices.Reverse(in.Rules)
	if in.Version("sb").Digest == version.Digest {
		t.Fatal("rule order should affect the digest")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodDelete || req.URL.Path != "/admin/v1/policies/10.0.0.1" ||
			req.URL.Query().Get("policy_id") != "sb+one" || req.URL.Query().Get("revision") != "42" {
			t.Errorf("unfenced delete: %s %s", req.Method, req.URL)
		}
	}))
	defer server.Close()
	client := cubeegress.New(server.URL, time.Second)
	if err := client.DeletePolicy(context.Background(), "10.0.0.1", input.Version("sb+one")); err != nil {
		t.Fatal(err)
	}
}
