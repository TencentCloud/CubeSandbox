package lifecycle

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	sandbox "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

func metaJSON(t *testing.T, meta *SandboxLifecycleMeta) string {
	t.Helper()
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	return string(b)
}

func TestNodePolicyBatchOmitsUnmigratedAndWrongRows(t *testing.T) {
	timeout := 0
	r := &fakeRedis{hmgetReply: []interface{}{
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "s", PolicyID: "p", TimeoutSeconds: &timeout, AutoPause: true}),
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "legacy", TimeoutSeconds: &timeout}),
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "unrelated", PolicyID: "p2", TimeoutSeconds: &timeout}),
	}}
	p := &storeTimeoutProvider{store: NewStore(r)}
	rows, err := p.LookupIdlePolicies(context.Background(), []string{"s", "legacy", "other"})
	if err != nil || len(rows) != 1 || rows["s"].OnTimeout != "pause" || rows["s"].PolicyID != "p" || rows["s"].TimeoutSeconds != 0 {
		t.Fatalf("unexpected node policy result: %+v, %v", rows, err)
	}
}

func TestNodePolicyAgeIncludesBatchProcessing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timeout := 10
		m := &SandboxLifecycleMeta{SandboxID: "s", PolicyID: "p", TimeoutSeconds: &timeout, CreatedAt: time.Now().UnixMilli()}
		p := idlePolicies(map[string]*SandboxLifecycleMeta{"s": m})["s"]
		data, err := json.Marshal(p)
		require.NoError(t, err)
		require.JSONEq(t, `{"sandbox_id":"s","policy_id":"p","timeout_seconds":10,"policy_age_ms":0}`, string(data))

		time.Sleep(2 * time.Second)
		p = idlePolicies(map[string]*SandboxLifecycleMeta{"s": m})["s"]
		time.Sleep(8 * time.Second) // Route checks and legacy upgrades before the response.
		data, err = json.Marshal(p)
		require.NoError(t, err)
		require.JSONEq(t, `{"sandbox_id":"s","policy_id":"p","timeout_seconds":10,"policy_age_ms":10000}`, string(data))
	})
}

func TestNodePolicyUpgradePreservesDeadline(t *testing.T) {
	seconds := 30
	m := &SandboxLifecycleMeta{SandboxID: "s", HostID: "n", InstanceType: "cubebox", TimeoutSeconds: &seconds, CreatedAt: 1000, EndAt: 31000}
	r := &fakeRedis{hgetReply: metaJSON(t, m)}
	p := &storeTimeoutProvider{store: NewStore(r)}
	pol, err := p.UpgradeIdlePolicy(context.Background(), "s")
	if err != nil || pol.PolicyID == "" || pol.TimeoutSeconds != 30 || pol.OnTimeout != "kill" {
		t.Fatalf("unexpected migration: %+v %v", pol, err)
	}
	calls := r.snapshot()
	if len(calls) != 2 || calls[0].cmd != "HGET" || calls[1].cmd != "HSET" {
		t.Fatalf("unexpected migration writes: %+v", calls)
	}
	var written SandboxLifecycleMeta
	if err := json.Unmarshal(calls[1].args[2].([]byte), &written); err != nil || written.CreatedAt != m.CreatedAt || written.EndAt != m.EndAt {
		t.Fatalf("migration rebased the deadline: %+v %v", written, err)
	}
	for _, raw := range []any{nil, "not-json", `{}`, `{"sandbox_id":"s","created_at":1000,"timeout_seconds":0}`} {
		r := &fakeRedis{hgetReply: raw}
		_, _ = (&storeTimeoutProvider{store: NewStore(r)}).UpgradeIdlePolicy(context.Background(), "s")
		if len(r.snapshot()) != 1 {
			t.Fatal("a missing or malformed row was migrated")
		}
		p := &storeTimeoutProvider{store: NewStore(r)}
		if end, err := p.RefreshTimeout(context.Background(), "s", 10); err == nil || end != 0 || len(r.snapshot()) != 2 {
			t.Fatalf("timeout refresh must not promote a missing or malformed row: %d %v", end, err)
		}
	}
}

func TestLookupDeadlinesMapsTheThreeStates(t *testing.T) {
	never := -1
	finite := 600
	reply := []interface{}{
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-never", TimeoutSeconds: &never}),
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-finite", EndAt: 1_800_000_000_000, TimeoutSeconds: &finite}),
		nil,
		"not-json",
	}
	provider := &storeTimeoutProvider{store: NewStore(&fakeRedis{hmgetReply: reply})}

	got, err := provider.LookupDeadlines(context.Background(),
		[]string{"sb-never", "sb-finite", "sb-missing", "sb-bad"})
	if err != nil {
		t.Fatalf("LookupDeadlines: %v", err)
	}

	neverInfo, ok := got["sb-never"]
	if !ok || !neverInfo.Found || neverInfo.EndAtMs != 0 ||
		neverInfo.TimeoutSeconds == nil || *neverInfo.TimeoutSeconds != -1 {
		t.Fatalf("never row: %+v (present=%v)", neverInfo, ok)
	}
	finiteInfo, ok := got["sb-finite"]
	if !ok || !finiteInfo.Found || finiteInfo.EndAtMs != 1_800_000_000_000 {
		t.Fatalf("finite row: %+v (present=%v)", finiteInfo, ok)
	}
	if _, ok := got["sb-missing"]; ok {
		t.Fatalf("a missing row must be absent, not found")
	}
	if _, ok := got["sb-bad"]; ok {
		t.Fatalf("an undecodable row must be absent, not found")
	}
}

func TestLookupDeadlinesDerivesEndAtOnlyForPositiveTimeouts(t *testing.T) {
	finite := 60
	never := -1
	zero := 0
	provider := &storeTimeoutProvider{store: NewStore(&fakeRedis{hmgetReply: []interface{}{
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-derived", CreatedAt: 1000, TimeoutSeconds: &finite}),
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-never", CreatedAt: 1000, TimeoutSeconds: &never}),
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-zero", CreatedAt: 1000, TimeoutSeconds: &zero}),
		metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-no-created", TimeoutSeconds: &finite}),
	}})}

	got, err := provider.LookupDeadlines(context.Background(),
		[]string{"sb-derived", "sb-never", "sb-zero", "sb-no-created"})
	if err != nil {
		t.Fatalf("LookupDeadlines: %v", err)
	}

	if got["sb-derived"].EndAtMs != 1000+60*1000 {
		t.Fatalf("derived endAt: %+v, want CreatedAt+timeout", got["sb-derived"])
	}
	if got["sb-never"].EndAtMs != 0 {
		t.Fatalf("never endAt: %+v, want 0", got["sb-never"])
	}
	if got["sb-zero"].EndAtMs != 0 {
		t.Fatalf("zero timeout endAt: %+v, want 0", got["sb-zero"])
	}
	if got["sb-no-created"].EndAtMs != 0 {
		t.Fatalf("no CreatedAt endAt: %+v, want 0", got["sb-no-created"])
	}
}

func TestLookupDeadlinesPropagatesRedisError(t *testing.T) {
	provider := &storeTimeoutProvider{store: NewStore(&fakeRedis{failHMGET: true})}

	got, err := provider.LookupDeadlines(context.Background(), []string{"sb-1"})
	if err == nil {
		t.Fatalf("a failed HMGET must surface an error, got map=%+v", got)
	}
}

func TestLookupDeadlinesWithoutStoreIsNoop(t *testing.T) {
	provider := &storeTimeoutProvider{}
	got, err := provider.LookupDeadlines(context.Background(), []string{"sb-1"})
	if err != nil || got != nil {
		t.Fatalf("nil store: got (%v, %v), want (nil, nil)", got, err)
	}
}

func TestLookupDeadlinesEmptyIDsSkipsRedis(t *testing.T) {
	r := &fakeRedis{}
	provider := &storeTimeoutProvider{store: NewStore(r)}

	for _, ids := range [][]string{nil, {}, {"", ""}} {
		got, err := provider.LookupDeadlines(context.Background(), ids)
		if err != nil || len(got) != 0 {
			t.Fatalf("ids=%v: got (%v, %v), want an empty result", ids, got, err)
		}
	}
	if calls := r.snapshot(); len(calls) != 0 {
		t.Fatalf("empty ids must not reach Redis: %+v", calls)
	}
}

func TestLookupDeadlinesProviderContract(t *testing.T) {
	// Guards the interface the sandbox package type-asserts on.
	var _ interface {
		LookupDeadlines(context.Context, []string) (map[string]sandbox.DeadlineInfo, error)
	} = (*storeTimeoutProvider)(nil)
}
