// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package log

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func resetCubeLog(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		CubeLog.SetOutput(io.Discard)
		CubeLog.SetTraceOutput(nil)
		CubeLog.GetLogger("onion").SetOutput(io.Discard)
	})
}

func TestInitConsoleWritesToStdout(t *testing.T) {
	resetCubeLog(t)

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
	}
	os.Stdout = w
	writeClosed := false
	t.Cleanup(func() {
		os.Stdout = old
		if !writeClosed {
			_ = w.Close()
		}
		_ = r.Close()
	})

	logPath := filepath.Join(t.TempDir(), "logs")
	Init(&Conf{Module: "console-test", Path: logPath, Level: "info", Console: true})

	if !CubeLog.GetDefaultLogger().IsConsoleWriter() {
		t.Fatal("default writer should be console")
	}
	if !CubeLog.GetLogger("Trace").IsConsoleWriter() {
		t.Fatal("trace writer should be console")
	}
	if !CubeLog.GetLogger("onion").IsConsoleWriter() {
		t.Fatal("onion writer should be console")
	}

	CubeLog.Infof("console-output-marker")
	_ = w.Close()
	writeClosed = true

	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stdout: %v", err)
	}
	if !strings.Contains(string(data), "console-output-marker") {
		t.Fatalf("console mode wrote %q, want marker", string(data))
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("console mode must not create %s", logPath)
	}
}

func TestOnChangeConfWarnsWhenConsoleDiffers(t *testing.T) {
	resetCubeLog(t)

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
	}
	os.Stdout = w
	writeClosed := false
	t.Cleanup(func() {
		os.Stdout = old
		if !writeClosed {
			_ = w.Close()
		}
		_ = r.Close()
	})

	Init(&Conf{Module: "console-reload-test", Path: filepath.Join(t.TempDir(), "logs"), Level: "info", Console: true})
	// Reloading to error level must still emit the startup-only warning before
	// raising the minimum level, and must not emit raw plaintext to stdout.
	OnChangeConf(&Conf{Console: false, Level: "error"})
	_ = w.Close()
	writeClosed = true

	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stdout: %v", err)
	}
	output := string(data)
	if !strings.Contains(output, "startup-only") {
		t.Fatalf("OnChangeConf wrote %q, want startup-only warning", output)
	}
	if strings.Contains(output, "\nsetLogLevel:") || strings.HasPrefix(output, "setLogLevel:") {
		t.Fatalf("OnChangeConf emitted raw plaintext to stdout: %q", output)
	}
}

func TestInitFileModeKeepsRollingWriter(t *testing.T) {
	resetCubeLog(t)

	logPath := filepath.Join(t.TempDir(), "logs")
	Init(&Conf{Module: "file-test", Path: logPath, Level: "info"})

	if CubeLog.GetDefaultLogger().IsConsoleWriter() {
		t.Fatal("file mode must not select the console writer")
	}

	CubeLog.Infof("file-mode-marker")

	entries, err := os.ReadDir(logPath)
	if err != nil {
		t.Fatalf("file mode should create %s: %v", logPath, err)
	}
	if len(entries) == 0 {
		t.Fatalf("file mode should create a log file under %s", logPath)
	}
}
