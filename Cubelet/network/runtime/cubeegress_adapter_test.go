package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
)

type fakeCubeEgressAdapter struct {
	configured  bool
	readyErr    error
	readyCalls  int
	putErr      error
	putErrs     []error
	getErr      error
	getCalls    int
	deleteErr   error
	verifyErr   error
	putCalls    int
	deleteCalls int
	verifyCalls int
	recorder    *createOrderRecorder
	status      cubeegress.PolicyStatus
	partial     bool
	lastDelete  cubeegress.PolicyVersion
	httpDeleted bool
}

func (f *fakeCubeEgressAdapter) Configured() bool {
	return f.configured
}

func (f *fakeCubeEgressAdapter) Ready(context.Context) error {
	f.readyCalls++
	return f.readyErr
}

func (f *fakeCubeEgressAdapter) GetPolicy(_ context.Context, _ string) (cubeegress.PolicyStatus, error) {
	f.getCalls++
	if f.getErr != nil {
		return cubeegress.PolicyStatus{}, f.getErr
	}
	if f.status == (cubeegress.PolicyStatus{}) {
		return f.status, &cubeegress.PermanentError{Status: 404}
	}
	return f.status, nil
}

func (f *fakeCubeEgressAdapter) PutPolicy(_ context.Context, _ string, id cubeegress.SandboxID, in *cubeegress.PolicyInput) error {
	if f.recorder != nil {
		f.recorder.record("cubeegress_put")
	}
	f.putCalls++
	err := f.putErr
	if len(f.putErrs) > 0 {
		err = f.putErrs[0]
		f.putErrs = f.putErrs[1:]
	}
	if err == nil || f.partial {
		version := in.Version(string(id))
		f.status.PolicyVersion = version
		if !f.partial {
			f.status.StreamPolicyID, f.status.StreamRevision, f.status.StreamDigest = version.PolicyID, version.Revision, version.Digest
		}
	}
	return err
}

func (f *fakeCubeEgressAdapter) DeletePolicy(_ context.Context, _ string, version cubeegress.PolicyVersion) error {
	if f.recorder != nil {
		f.recorder.record("cubeegress_delete")
	}
	f.deleteCalls++
	f.lastDelete = version
	if f.httpDeleted {
		f.status.PolicyVersion = cubeegress.PolicyVersion{}
	} else if f.deleteErr == nil {
		f.status = cubeegress.PolicyStatus{}
	}
	return f.deleteErr
}

func (f *fakeCubeEgressAdapter) VerifyPolicyAbsent(_ context.Context, _ string) error {
	if f.recorder != nil {
		f.recorder.record("cubeegress_verify")
	}
	f.verifyCalls++
	return f.verifyErr
}

func TestPushEgressForStateRetriesTransientFailures(t *testing.T) {
	oldDelays := egressCreatePushRetryDelays
	egressCreatePushRetryDelays = []time.Duration{0, 0}
	defer func() { egressCreatePushRetryDelays = oldDelays }()

	adapter := &fakeCubeEgressAdapter{configured: true, putErrs: []error{
		errors.New("temporary unavailable"),
		errors.New("connection refused"),
		nil,
	}}
	controller := &NetworkController{cubeEgressAdapter: adapter}
	state := newEgressPolicyTestState()

	if err := controller.pushEgressForState(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	if adapter.putCalls != 3 {
		t.Fatalf("putCalls = %d, want 3", adapter.putCalls)
	}
}

func TestPushEgressForStateReturnsTransientErrorAfterRetries(t *testing.T) {
	oldDelays := egressCreatePushRetryDelays
	egressCreatePushRetryDelays = []time.Duration{0, 0}
	defer func() { egressCreatePushRetryDelays = oldDelays }()

	adapter := &fakeCubeEgressAdapter{configured: true, putErr: errors.New("temporary unavailable")}
	controller := &NetworkController{cubeEgressAdapter: adapter}
	state := newEgressPolicyTestState()

	if err := controller.pushEgressForState(context.Background(), state); err == nil {
		t.Fatal("expected put error")
	}
	if adapter.putCalls != 3 {
		t.Fatalf("putCalls = %d, want 3", adapter.putCalls)
	}
}

func TestPushEgressForStateDoesNotRetryPermanentError(t *testing.T) {
	adapter := &fakeCubeEgressAdapter{configured: true, putErr: &cubeegress.PermanentError{Status: 400, Body: "bad request"}}
	controller := &NetworkController{cubeEgressAdapter: adapter}
	state := newEgressPolicyTestState()

	if err := controller.pushEgressForState(context.Background(), state); err == nil {
		t.Fatal("expected permanent error")
	}
	if adapter.putCalls != 1 {
		t.Fatalf("putCalls = %d, want 1", adapter.putCalls)
	}
}

func TestEgressPolicyUsesSandboxID(t *testing.T) {
	oldDelays := egressCreatePushRetryDelays
	egressCreatePushRetryDelays = []time.Duration{0, 0}
	defer func() { egressCreatePushRetryDelays = oldDelays }()

	for _, tc := range []struct {
		name     string
		update   bool
		attempts int
	}{
		{name: "create", attempts: 1},
		{name: "retry", attempts: 2},
		{name: "update", update: true, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newEgressPolicyTestState()
			var pushed []map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					if len(pushed) < tc.attempts {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					body := pushed[len(pushed)-1]
					_ = json.NewEncoder(w).Encode(map[string]any{
						"policy_id": body["policy_id"], "revision": body["revision"], "digest": body["digest"],
						"stream_policy_id": body["policy_id"], "stream_revision": body["revision"], "stream_digest": body["digest"],
					})
					return
				}
				if r.Method != http.MethodPut || r.URL.Path != "/admin/v1/policies/"+state.SandboxIP {
					t.Errorf("request = %s %s, want PUT policy by sandbox IP", r.Method, r.URL.Path)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode policy: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				pushed = append(pushed, body)
				if len(pushed) < tc.attempts {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			defer server.Close()
			controller := &NetworkController{
				cubeEgressAdapter: cubeegress.New(server.URL, time.Second),
				states:            map[string]*managedState{state.SandboxID: state},
			}
			ctx := context.Background()
			if tc.update {
				cfg := newEgressPolicyTestState().CubeNetworkConfig
				cfg.Rules[0].Name = "updated-rule"
				cfg.Rules[0].Action.Allow = false
				state.CubeNetworkConfig = cfg
				state.PolicyRevision = 2
			}
			if err := controller.pushEgressForState(ctx, state); err != nil {
				t.Fatal(err)
			}
			if len(pushed) != tc.attempts {
				t.Fatalf("PUT count = %d, want %d", len(pushed), tc.attempts)
			}
			dump, err := controller.DumpEgressPolicies(ctx)
			if err != nil {
				t.Fatal(err)
			}
			body := dump[state.SandboxIP]
			if len(dump) != 1 || body["policy_id"] != state.SandboxID {
				t.Errorf("dump = %v, want IP-keyed policy with ID %q", dump, state.SandboxID)
			}
			dumpJSON, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			for i, policy := range pushed {
				if policy["policy_id"] != state.SandboxID {
					t.Errorf("PUT %d policy_id = %v, want %q", i, policy["policy_id"], state.SandboxID)
				}
				pushJSON, err := json.Marshal(policy)
				if err != nil {
					t.Fatal(err)
				}
				if string(pushJSON) != string(dumpJSON) {
					t.Errorf("PUT %d = %s, bootstrap = %s", i, pushJSON, dumpJSON)
				}
			}
		})
	}
}

func TestEgressPolicyOmitsSandboxesWithoutRules(t *testing.T) {
	adapter := &fakeCubeEgressAdapter{configured: true}
	withRules := newEgressPolicyTestState()
	controller := &NetworkController{
		cubeEgressAdapter: adapter,
		states:            map[string]*managedState{withRules.SandboxID: withRules},
	}
	for i, cfg := range []*CubeNetworkConfig{nil, {}, {Rules: []*EgressRule{nil}}} {
		state := newEgressPolicyTestState()
		state.SandboxID = fmt.Sprintf("sandbox-without-rules-%d", i)
		state.SandboxIP = fmt.Sprintf("10.0.0.%d", i+3)
		state.CubeNetworkConfig = cfg
		controller.states[state.SandboxID] = state
		if err := controller.pushEgressForState(context.Background(), state); err != nil {
			t.Fatal(err)
		}
		dump, err := controller.DumpEgressPolicies(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if adapter.putCalls != 0 || len(dump) != 1 || dump[withRules.SandboxIP]["policy_id"] != withRules.SandboxID {
			t.Errorf("case %d: PUT count = %d, dump = %v, want only the existing policy", i, adapter.putCalls, dump)
		}
	}
}

func newEgressPolicyTestState() *managedState {
	return &managedState{persistedState: persistedState{
		SandboxID: "sandbox1",
		SandboxIP: "10.0.0.2",
		CubeNetworkConfig: &CubeNetworkConfig{Rules: []*EgressRule{{
			Name:   "rule1",
			Action: &EgressRuleAction{Allow: true},
		}}},
	}}
}

func TestDeleteEgressForStateDeletesAndVerifies(t *testing.T) {
	adapter := &fakeCubeEgressAdapter{configured: true}
	controller := &NetworkController{cubeEgressAdapter: adapter}

	if err := controller.deleteEgressForState(context.Background(), &newEgressPolicyTestState().persistedState); err != nil {
		t.Fatal(err)
	}
	if adapter.deleteCalls != 1 || adapter.verifyCalls != 1 {
		t.Fatalf("deleteCalls=%d verifyCalls=%d, want 1/1", adapter.deleteCalls, adapter.verifyCalls)
	}
}

func TestDeleteEgressKeepsOwnerWithAndWithoutRevision(t *testing.T) {
	for _, rev := range []uint64{0, 42} {
		want := "policy_id=old+owner"
		if rev != 0 {
			want += "&revision=42"
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete || r.URL.RawQuery != want {
				t.Errorf("got %s %s, want DELETE with %s", r.Method, r.URL, want)
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(server.Close)
		client := cubeegress.New(server.URL, time.Second)
		version := cubeegress.PolicyVersion{PolicyID: "old owner", Revision: rev}
		if err := client.DeletePolicy(context.Background(), "10.30.0.9", version); err != nil {
			t.Fatal(err)
		}
	}
}

func TestToEgressInputSeparatesDomainAndIPGrantsWithoutPerSandboxDenyCIDRs(t *testing.T) {
	cfg := &CubeNetworkConfig{
		AllowOut: []string{
			"1.2.3.4",
			"192.0.2.7/24",
			"198.51.100.9/32:8443:tcp",
			"198.51.100.10:443:UDP",
			"198.51.100.11:icmp",
			"example.com",
			"EXAMPLE.com.:443:https",
			"api.example.com:8080:http",
			"grpc.example.com:9443:https",
		},
		DenyOut: []string{"0.0.0.0/0", "198.51.100.0/24", "203.0.113.7"},
	}
	in, err := toEgressInput(cfg)
	if err != nil || in == nil {
		t.Fatalf("toEgressInput returned %v: %v", in, err)
	}
	if len(in.Rules) != 0 || !reflect.DeepEqual(in.AllowOutDomains, []cubeegress.DomainGrant{
		{Domain: "example.com", Port: 80, Scheme: "http"},
		{Domain: "example.com", Port: 443, Scheme: "https"},
		{Domain: "api.example.com", Port: 8080, Scheme: "http"},
		{Domain: "grpc.example.com", Port: 9443, Scheme: "https"},
	}) || !reflect.DeepEqual(in.AllowOutIPs, []cubeegress.IPGrant{
		{CIDR: "1.2.3.4/32", Proto: "any"},
		{CIDR: "192.0.2.0/24", Proto: "any"},
		{CIDR: "198.51.100.9/32", Port: 8443, Proto: "tcp"},
	}) {
		t.Fatalf("unexpected proxy policy: %+v", in)
	}
	body := cubeegress.BuildPolicyBody("sb-1", in)
	if body == nil {
		t.Fatal("BuildPolicyBody returned nil")
	}
	if _, hasDenyCIDRs := body["deny_cidrs"]; hasDenyCIDRs {
		t.Fatalf("BuildPolicyBody must not emit per-sandbox deny_cidrs: %+v", body)
	}
}

func TestPushAndSyncEgressFailClosedWithoutCubeEgress(t *testing.T) {
	controller := &NetworkController{cubeEgressAdapter: nil}
	state := newEgressPolicyTestState()
	if err := controller.pushEgressForState(context.Background(), state); err == nil {
		t.Fatal("pushEgressForState succeeded without CubeEgress configured, want fail-closed error")
	}
	domainCfg := &CubeNetworkConfig{AllowOut: []string{"example.com"}, DenyOut: []string{"0.0.0.0/0"}}
	if err := controller.replacePolicy(context.Background(), state, domainCfg, nil); err == nil {
		t.Fatal("replacePolicy succeeded without CubeEgress configured, want fail-closed error")
	}
	// IP-only policy without CubeEgress still succeeds.
	ipOnlyState := &managedState{persistedState: persistedState{
		SandboxID:         "sb-ip",
		SandboxIP:         "10.0.0.9",
		CubeNetworkConfig: &CubeNetworkConfig{AllowOut: []string{"1.2.3.4"}},
	}}
	if err := controller.pushEgressForState(context.Background(), ipOnlyState); err != nil {
		t.Fatalf("IP-only pushEgressForState error=%v", err)
	}
}
