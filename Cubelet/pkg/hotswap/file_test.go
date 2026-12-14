// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package hotswap

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

type testConfig struct {
	Value string `yaml:"value"`
}

type recordingListener struct {
	mu     sync.Mutex
	events []string
}

func (l *recordingListener) OnEvent(data interface{}) {
	cfg := data.(*testConfig)
	l.mu.Lock()
	l.events = append(l.events, cfg.Value)
	l.mu.Unlock()
}

func (l *recordingListener) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func newTestFileOperator(t *testing.T, initialYAML string) (*FileOperator, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "conf.yaml")
	if err := os.WriteFile(path, []byte(initialYAML), 0o644); err != nil {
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
	return op, path
}

func TestReloadDetectsChanges(t *testing.T) {
	op, path := newTestFileOperator(t, "value: 24h\n")
	rec := &recordingListener{}
	op.AppendWatcher(rec)

	// Unchanged content must be a no-op.
	if op.reload(path) {
		t.Fatal("expected unchanged reload to return false")
	}
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("expected 0 events on unchanged reload, got %v", got)
	}

	// Case-only changes (e.g. fixing an invalid "72H" duration to "72h") must
	// trigger reload and notify listeners, as must reverting back to "24h".
	for _, next := range []string{"72H", "72h", "24h"} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("value: %s\n", next)), 0o644); err != nil {
			t.Fatal(err)
		}
		if !op.reload(path) {
			t.Fatalf("expected reload(%q) to return true", next)
		}
		if got := op.Load().(*testConfig).Value; got != next {
			t.Fatalf("Load().Value = %q, want %q", got, next)
		}
	}

	wantEvents := []string{"72H", "72h", "24h"}
	if got := rec.snapshot(); !slices.Equal(got, wantEvents) {
		t.Fatalf("listener events = %v, want %v", got, wantEvents)
	}
}

func TestReloadConcurrency(t *testing.T) {
	op, path := newTestFileOperator(t, "value: init\n")
	rec := &recordingListener{}
	op.AppendWatcher(rec)

	// Concurrent reloads (exercising reloadMu), Load, and AppendWatcher must be race-free.
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := os.WriteFile(path, []byte(fmt.Sprintf("value: w1-%d\n", i)), 0o644); err != nil {
				t.Errorf("WriteFile w1: %v", err)
				return
			}
			op.reload(path)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			op.reload(path)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if cfg := op.Load().(*testConfig); cfg == nil {
				t.Errorf("Load returned nil")
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			op.AppendWatcher(&recordingListener{})
		}
	}()
	wg.Wait()

	if err := os.WriteFile(path, []byte("value: final\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !op.reload(path) {
		t.Fatal("expected final reload to notify")
	}
	if got := op.Load().(*testConfig).Value; got != "final" {
		t.Fatalf("Load().Value = %q, want final", got)
	}
	events := rec.snapshot()
	if len(events) == 0 || events[len(events)-1] != "final" {
		t.Fatalf("expected final notification to reach listener, got events=%v", events)
	}
}
