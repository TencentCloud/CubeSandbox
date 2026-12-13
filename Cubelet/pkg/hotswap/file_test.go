// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package hotswap

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

type testConfig struct {
	Value string `yaml:"value"`
}

type testRetryableListener struct {
	events []string
	failOn string
}

func (l *testRetryableListener) OnEvent(data interface{}) {
	l.OnEventResult(data)
}

func (l *testRetryableListener) OnEventResult(data interface{}) bool {
	cfg := data.(*testConfig)
	l.events = append(l.events, cfg.Value)
	return cfg.Value != l.failOn
}

// Regression test for A -> B (fail) -> A rollback:
// When notify(B) fails, backupOldCfg remains A. Rolling the file back to A must
// still re-notify listeners so error state recorded during B is cleared.
func TestReloadRollbackAfterFailedNotifyReNotifies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf.yaml")
	if err := os.WriteFile(path, []byte("value: A\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	op, err := NewWatcher(path, 60, &testConfig{})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	initCfg, err := op.load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	initBytes, err := yaml.Marshal(initCfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	op.backupOldCfg = initBytes
	op.data = initCfg

	listener := &testRetryableListener{failOn: "B"}
	op.AppendWatcher(listener)

	// No-op reload on unchanged A must not notify.
	if op.reload(path) {
		t.Fatal("expected unchanged reload to return false")
	}
	if len(listener.events) != 0 {
		t.Fatalf("expected 0 events on unchanged reload, got %v", listener.events)
	}

	// Transition A -> B (fails): notify runs, returns false, data stays A.
	if err := os.WriteFile(path, []byte("value: B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !op.reload(path) {
		t.Fatal("expected reload(B) to attempt notification")
	}
	if got := op.Load().(*testConfig).Value; got != "A" {
		t.Fatalf("Load().Value = %q after failed notify, want A", got)
	}

	// Roll back B -> A: bytes equal backupOldCfg (A), yet reload MUST re-notify A.
	if err := os.WriteFile(path, []byte("value: A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !op.reload(path) {
		t.Fatal("expected rollback reload(A) to re-notify after failed B")
	}
	if len(listener.events) != 2 || listener.events[0] != "B" || listener.events[1] != "A" {
		t.Fatalf("listener events = %v, want [B A]", listener.events)
	}

	// Subsequent unchanged A is a no-op again once lastNotifyFailed is cleared.
	if op.reload(path) {
		t.Fatal("expected unchanged A after recovery to be a no-op")
	}
}
