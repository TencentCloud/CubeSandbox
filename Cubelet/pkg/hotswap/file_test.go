// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package hotswap

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testConfig struct {
	Common *struct {
		Enabled bool `yaml:"enabled"`
	} `yaml:"common"`
}

type recordingListener struct {
	events []*testConfig
}

func (l *recordingListener) OnEvent(data interface{}) {
	l.events = append(l.events, data.(*testConfig))
}

func TestFileOperatorRejectsEmptyAndNullYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf.yaml")

	// Empty file must fail Init instead of silently returning zero-value config.
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	w, err := NewWatcher(path, 60, &testConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Init(); err == nil {
		_ = w.Close()
		t.Fatal("expected Init to reject empty config file")
	}

	// Start with a valid config using reload directly (without spawning fsnotify)
	// so reload behavior is deterministic and race-free.
	valid1 := "common:\n  enabled: true\n"
	if err := os.WriteFile(path, []byte(valid1), 0644); err != nil {
		t.Fatal(err)
	}
	w, err = NewWatcher(path, 60, &testConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !w.reload(path) {
		t.Fatal("expected initial valid config to load")
	}
	if got := w.Load().(*testConfig); got.Common == nil || !got.Common.Enabled {
		t.Fatalf("unexpected initial config: %+v", got)
	}
	rec := &recordingListener{}
	w.AppendWatcher(rec)

	// Empty, whitespace-only, comment-only, and null YAML documents must be
	// rejected on reload without firing listeners or overwriting last-known-good state.
	for name, content := range map[string]string{
		"empty":        "",
		"whitespace":   "   \n\t\n",
		"comment_only": "# half-written comment\n",
		"null_scalar":  "null\n",
		"tilde_null":   "~\n",
		"doc_marker":   "---\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if w.reload(path) {
			t.Fatalf("%s: expected reload to fail and keep last-known-good config", name)
		}
		if len(rec.events) != 0 {
			t.Fatalf("%s: listener unexpectedly fired %d times", name, len(rec.events))
		}
		cur := w.Load().(*testConfig)
		if cur.Common == nil || !cur.Common.Enabled {
			t.Fatalf("%s: last-known-good state lost: %+v", name, cur)
		}
	}

	// Rewriting the same valid config after a transient truncation should not
	// spuriously notify; writing a genuinely updated config should notify once.
	if err := os.WriteFile(path, []byte(valid1), 0644); err != nil {
		t.Fatal(err)
	}
	if w.reload(path) {
		t.Fatal("unchanged valid config after failed reload should not report change")
	}

	valid2 := "common:\n  enabled: false\n"
	if err := os.WriteFile(path, []byte(valid2), 0644); err != nil {
		t.Fatal(err)
	}
	if !w.reload(path) {
		t.Fatal("expected updated valid config to reload")
	}
	if len(rec.events) != 1 || rec.events[0].Common == nil || rec.events[0].Common.Enabled {
		t.Fatalf("unexpected listener events after valid update: %+v", rec.events)
	}
}

type chanListener struct {
	ch chan *testConfig
}

func (l *chanListener) OnEvent(data interface{}) {
	l.ch <- data.(*testConfig)
}

func TestFileOperatorReloadsOnAtomicRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf.yaml")
	if err := os.WriteFile(path, []byte("common:\n  enabled: false\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Long syncInterval ensures the reload is triggered by fsnotify (Rename/Remove),
	// not by the fallback polling ticker.
	w, err := NewWatcher(path, 60, &testConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan *testConfig, 4)
	w.AppendWatcher(&chanListener{ch: ch})
	if _, err := w.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// First atomic replace (rename over watched path).
	tmp1 := filepath.Join(dir, "conf.yaml.tmp1")
	if err := os.WriteFile(tmp1, []byte("common:\n  enabled: true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp1, path); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got.Common == nil || !got.Common.Enabled {
			t.Fatalf("first atomic rename: unexpected config %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reload after first atomic rename")
	}

	// Second atomic replace verifies the watcher re-attached to the new inode.
	tmp2 := filepath.Join(dir, "conf.yaml.tmp2")
	if err := os.WriteFile(tmp2, []byte("common:\n  enabled: false\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp2, path); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got.Common == nil || got.Common.Enabled {
			t.Fatalf("second atomic rename: unexpected config %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reload after second atomic rename")
	}
}
