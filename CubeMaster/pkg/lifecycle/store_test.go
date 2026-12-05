// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

type recordedCall struct {
	cmd  string
	args []interface{}
}

type fakeRedis struct {
	mu         sync.Mutex
	calls      []recordedCall
	failHSET   bool
	failHDEL   bool
	failHMGET  bool
	hgetReply  interface{}
	hmgetReply interface{}
	hmgetFunc  func(args ...interface{}) interface{}
}

func (f *fakeRedis) Do(cmd string, args ...interface{}) (interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recordedCall{cmd: cmd, args: append([]interface{}(nil), args...)})
	switch cmd {
	case "HGET":
		return f.hgetReply, nil
	case "HSET":
		if f.failHSET {
			return nil, errors.New("HSET boom")
		}
	case "HDEL":
		if f.failHDEL {
			return nil, errors.New("HDEL boom")
		}
	case "HMGET":
		if f.failHMGET {
			return nil, errors.New("HMGET boom")
		}
		if f.hmgetFunc != nil {
			return f.hmgetFunc(args...), nil
		}
		return f.hmgetReply, nil
	default:
		return nil, fmt.Errorf("unexpected command %q", cmd)
	}
	return "OK", nil
}

func (f *fakeRedis) snapshot() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedCall(nil), f.calls...)
}

func TestPolicyRevisionsArePersisted(t *testing.T) {
	r := &fakeRedis{}
	s := NewStore(r)
	seconds := 60
	meta := &SandboxLifecycleMeta{SandboxID: "s", TimeoutSeconds: &seconds, AutoPause: true}
	var previous string
	for i := 0; i < 2; i++ {
		if err := s.writePolicy(meta); err != nil || meta.PolicyID == "" || meta.PolicyID == previous {
			t.Fatal("missing new policy revision", err)
		}
		previous = meta.PolicyID
		calls := r.snapshot()
		if len(calls) != i+1 || calls[i].cmd != "HSET" || calls[i].args[0] != MetaKey || calls[i].args[1] != "s" {
			t.Fatalf("unexpected writes: %v", calls)
		}
		var stored SandboxLifecycleMeta
		if err := json.Unmarshal(calls[i].args[2].([]byte), &stored); err != nil || !reflect.DeepEqual(&stored, meta) {
			t.Fatalf("stored policy: %+v, %v", stored, err)
		}
	}
	r.failHSET = true
	if err := s.writePolicy(meta); err == nil {
		t.Fatal("policy write failure was lost")
	}
}

func TestAfterDestroyRemovesOnlyPolicyAndReportsFailure(t *testing.T) {
	prev := getDefaultStore()
	t.Cleanup(func() { setDefaultStore(prev) })
	for _, fail := range []bool{false, true} {
		r := &fakeRedis{failHDEL: fail}
		setDefaultStore(NewStore(r))
		err := onAfterDestroy(context.Background(), "s")
		want := []recordedCall{{cmd: "HDEL", args: []interface{}{MetaKey, "s"}}}
		if (err != nil) != fail || !reflect.DeepEqual(r.snapshot(), want) {
			t.Fatalf("commands=%v error=%v", r.snapshot(), err)
		}
	}
}

func TestCleanupPolicyDistinguishesAbsentFromUntrusted(t *testing.T) {
	for _, tc := range []struct {
		reply any
		want  string
		bad   bool
	}{
		{nil, "", false},
		{[]byte(`{"sandbox_id":"s","policy_id":"p","timeout_seconds":10}`), "p", false},
		{[]byte(`{"sandbox_id":"other","policy_id":"p","timeout_seconds":10}`), "", true},
		{[]byte(`{"sandbox_id":"s","policy_id":"p","timeout_seconds":-1}`), "", true},
		{[]byte(`{`), "", true},
		{[]byte{}, "", true},
	} {
		p := &storeTimeoutProvider{store: NewStore(&fakeRedis{hgetReply: tc.reply})}
		got, err := p.CleanupPolicyID(context.Background(), "s")
		if got != tc.want || (err != nil) != tc.bad {
			t.Fatalf("policy read returned %q, %v; want %q, bad=%v", got, err, tc.want, tc.bad)
		}
	}
}

func TestStoreLoadMetasUsesOneHMGET(t *testing.T) {
	timeout := 60
	first := metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-1", EndAt: 1234})
	second := metaJSON(t, &SandboxLifecycleMeta{SandboxID: "sb-2", CreatedAt: 2000, TimeoutSeconds: &timeout})
	r := &fakeRedis{hmgetReply: []interface{}{[]byte(first), nil, second, []byte("invalid")}}
	got, err := NewStore(r).LoadMetas(context.Background(), []string{"sb-1", "", "sb-missing", "sb-2", "sb-1", "sb-bad"})
	if err != nil || len(got) != 2 || got["sb-1"].EndAt != 1234 || got["sb-2"].CreatedAt != 2000 {
		t.Fatalf("unexpected metas: %+v, %v", got, err)
	}
	want := []recordedCall{{cmd: "HMGET", args: []interface{}{MetaKey, "sb-1", "sb-missing", "sb-2", "sb-bad"}}}
	if calls := r.snapshot(); !reflect.DeepEqual(calls, want) {
		t.Fatalf("HMGET: got %+v want %+v", calls, want)
	}
}

func TestStoreLoadMetasUsesBoundedBatches(t *testing.T) {
	ids := make([]string, loadMetasBatchSize+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("sb-%d", i)
	}
	r := &fakeRedis{hmgetFunc: func(args ...interface{}) interface{} {
		return make([]interface{}, len(args)-1)
	}}
	if _, err := NewStore(r).LoadMetas(context.Background(), ids); err != nil {
		t.Fatalf("LoadMetas: %v", err)
	}
	calls := r.snapshot()
	if len(calls) != 2 || len(calls[0].args) != loadMetasBatchSize+1 || len(calls[1].args) != 2 {
		t.Fatalf("unexpected HMGET batches: %+v", calls)
	}
}

func TestStoreLoadMetasReturnsRedisError(t *testing.T) {
	r := &fakeRedis{failHMGET: true}
	if _, err := NewStore(r).LoadMetas(context.Background(), []string{"sb-1"}); err == nil {
		t.Fatal("expected HMGET error")
	}
}

func TestStoreLoadMetasRejectsWrongCardinality(t *testing.T) {
	r := &fakeRedis{hmgetReply: []interface{}{nil}}
	if _, err := NewStore(r).LoadMetas(context.Background(), []string{"sb-1", "sb-2"}); err == nil {
		t.Fatal("expected HMGET cardinality error")
	}
}

func TestStoreLoadMetasSkipsRedisForEmptyIDs(t *testing.T) {
	r := &fakeRedis{}
	got, err := NewStore(r).LoadMetas(context.Background(), []string{"", ""})
	if err != nil || len(got) != 0 || len(r.snapshot()) != 0 {
		t.Fatalf("LoadMetas empty: got %+v err %v calls %+v", got, err, r.snapshot())
	}
}

func TestSandboxLifecycleMeta_JSONRoundTrip(t *testing.T) {
	timeout := 60
	in := SandboxLifecycleMeta{
		SandboxID:      "sbx-1",
		TemplateID:     "tpl-1",
		HostID:         "host-1",
		HostIP:         "10.0.0.1",
		InstanceType:   "cubebox",
		TimeoutSeconds: &timeout,
		AutoPause:      true,
		AutoResume:     true,
		CreatedAt:      1700000000000,
	}
	var out SandboxLifecycleMeta
	if err := json.Unmarshal([]byte(metaJSON(t, &in)), &out); err != nil || !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip mismatch: got %+v want %+v: %v", out, in, err)
	}
}
