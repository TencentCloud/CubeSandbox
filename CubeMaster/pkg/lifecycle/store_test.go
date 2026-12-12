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

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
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

func TestOnAfterCreateEvacuationReplaySkipsReLocking(t *testing.T) {
	prev := getDefaultStore()
	t.Cleanup(func() { setDefaultStore(prev) })

	existingTimeout := 180
	existing := metaJSON(t, &SandboxLifecycleMeta{
		SandboxID:      "sb-evac",
		TimeoutSeconds: &existingTimeout,
		CreatedAt:      1000,
		EndAt:          181000,
	})
	r := &fakeRedis{hgetReply: []byte(existing)}
	setDefaultStore(NewStore(r))

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFuncReturn(sandbox.IsEvacuationReplay, true)
	patches.ApplyFunc(sandboxlock.WithLock, func(context.Context, string, sandboxlock.Options, func(context.Context) error) error {
		t.Fatal("onAfterCreate must not re-acquire sandboxlock during evacuation replay")
		return nil
	})

	reqTimeout := -1
	err := onAfterCreate(context.Background(), "sb-evac", "node-2", "10.0.0.2", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Timeout:      &reqTimeout,
	})
	if err != nil {
		t.Fatalf("onAfterCreate(evacuation replay): %v", err)
	}
	calls := r.snapshot()
	if len(calls) != 2 || calls[0].cmd != "HGET" || calls[1].cmd != "HSET" {
		t.Fatalf("unexpected redis commands: %+v", calls)
	}
	var written SandboxLifecycleMeta
	if err := json.Unmarshal(calls[1].args[2].([]byte), &written); err != nil {
		t.Fatalf("unmarshal written meta: %v", err)
	}
	if written.PolicyID == "" || written.TimeoutSeconds == nil || *written.TimeoutSeconds != 180 || written.HostID != "node-2" {
		t.Fatalf("unexpected written meta: %+v", written)
	}

	// Verify TimeoutSeconds == -1 preserves EndAt == 0 even when req.Timeout is finite.
	never := -1
	existingNever := metaJSON(t, &SandboxLifecycleMeta{
		SandboxID:      "sb-evac-never",
		TimeoutSeconds: &never,
		CreatedAt:      1000,
		EndAt:          0,
	})
	rNever := &fakeRedis{hgetReply: []byte(existingNever)}
	setDefaultStore(NewStore(rNever))
	finiteReqTimeout := 120
	if err := onAfterCreate(context.Background(), "sb-evac-never", "node-2", "10.0.0.2", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Timeout:      &finiteReqTimeout,
	}); err != nil {
		t.Fatalf("onAfterCreate(evacuation replay never): %v", err)
	}
	var writtenNever SandboxLifecycleMeta
	if err := json.Unmarshal(rNever.snapshot()[1].args[2].([]byte), &writtenNever); err != nil {
		t.Fatalf("unmarshal writtenNever: %v", err)
	}
	if writtenNever.TimeoutSeconds == nil || *writtenNever.TimeoutSeconds != -1 || writtenNever.EndAt != 0 {
		t.Fatalf("expected TimeoutSeconds=-1 and EndAt=0, got %+v", writtenNever)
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
