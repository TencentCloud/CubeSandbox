// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package logging

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func resetCubeLog(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		cubelog.SetOutput(io.Discard)
		cubelog.SetTraceOutput(nil)
	})
}

func TestGUsesRequestTraceContext(t *testing.T) {
	ctx := context.Background()
	entry := G(ctx)
	if entry == nil {
		t.Fatal("G returned nil entry")
	}
	stored := WithLogger(ctx, entry)
	if got := G(stored); got != entry {
		t.Fatal("G did not return the entry stored in context")
	}
}

func TestInitConsoleWritesToStdout(t *testing.T) {
	resetCubeLog(t)
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = old
		_ = w.Close()
	})
	defer r.Close()

	logDir := filepath.Join(t.TempDir(), "logs")
	Init(Options{Console: true, LogDir: logDir})
	cubelog.Infof("cubeops-console-marker")
	_ = w.Close()

	if !cubelog.GetDefaultLogger().IsConsoleWriter() {
		t.Fatal("console mode should install the console writer")
	}
	if _, err := os.Stat(logDir); !os.IsNotExist(err) {
		t.Fatalf("console mode must not create %s", logDir)
	}

	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stdout: %v", err)
	}
	if !strings.Contains(string(data), "cubeops-console-marker") {
		t.Fatalf("console mode wrote %q, want marker", string(data))
	}
}

func TestInitFileModeCreatesRollingWriter(t *testing.T) {
	resetCubeLog(t)
	logDir := t.TempDir()

	Init(Options{LogDir: logDir})
	cubelog.Infof("cubeops-file-marker")

	path := filepath.Join(logDir, "cubeops-req.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected %s: %v", path, err)
	}
	if !strings.Contains(string(data), "cubeops-file-marker") {
		t.Fatalf("%s does not contain the marker: %q", path, string(data))
	}
}

func TestParseCubeLogLevel(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want cubelog.LogLevel
	}{
		{name: "debug", in: "debug", want: cubelog.DEBUG},
		{name: "warning", in: "warning", want: cubelog.WARN},
		{name: "error", in: "error", want: cubelog.ERROR},
		{name: "default", in: "unknown", want: cubelog.INFO},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseCubeLogLevel(tt.in); got != tt.want {
				t.Errorf("parseCubeLogLevel(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}
