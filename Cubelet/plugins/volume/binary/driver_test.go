// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package binary

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
)

func writeAttachStub(t *testing.T, dir, argsFile string) string {
	t.Helper()
	wrapper := filepath.Join(dir, "wrapper.sh")
	content := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" > \"" + argsFile + "\"\n" +
		"base=\"\"\n" +
		"prev=\"\"\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$prev\" = \"--volume-base-dir\" ]; then base=\"$a\"; fi\n" +
		"  prev=\"$a\"\n" +
		"done\n" +
		"mkdir -p \"$base/vol-1\"\n" +
		"printf '%s\\n' \"{\\\"host_path\\\":\\\"$base/vol-1\\\",\\\"metadata\\\":{},\\\"error\\\":\\\"\\\"}\"\n"
	if err := os.WriteFile(wrapper, []byte(content), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

// Not parallel: each test writes its stub script and execs it immediately, and
// a concurrent fork elsewhere in the package can inherit the still-open write
// descriptor, making execve fail with ETXTBSY ("text file busy").
func TestAttachPassesPrivateDataFlag(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	wrapper := writeAttachStub(t, dir, argsFile)

	p := New("cos")
	if err := p.Init(context.Background(), volume.PluginConfig{BinaryPath: wrapper}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	baseDir := filepath.Join(dir, "plugin-base")
	res, err := p.Attach(context.Background(), &volume.AttachRequest{
		SandboxID:     "sb-1",
		Namespace:     "default",
		VolumeID:      "vol-1",
		Driver:        "cos",
		VolumeBaseDir: baseDir,
		PrivateData:   "volumes/vol-1/",
		RefCount:      0,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	wantHost := filepath.Join(baseDir, "vol-1")
	if res.HostPath != wantHost {
		t.Fatalf("host_path=%q want %q", res.HostPath, wantHost)
	}

	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	if !strings.Contains(string(raw), "--private-data volumes/vol-1/") {
		t.Fatalf("Attach argv missing --private-data; got %q", raw)
	}
}

// Not parallel, for the same reason as TestAttachPassesPrivateDataFlag.
func TestAttachPassesEmptyPrivateDataFlag(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	wrapper := writeAttachStub(t, dir, argsFile)

	p := New("cos")
	if err := p.Init(context.Background(), volume.PluginConfig{BinaryPath: wrapper}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	baseDir := filepath.Join(dir, "plugin-base")
	if _, err := p.Attach(context.Background(), &volume.AttachRequest{
		SandboxID:     "sb-1",
		Namespace:     "default",
		VolumeID:      "vol-1",
		VolumeBaseDir: baseDir,
		PrivateData:   "",
	}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	if strings.Contains(string(raw), "--private-data") {
		t.Fatalf("empty private_data must omit --private-data flag; got %q", raw)
	}
}

func TestAttachRejectsNULStateBeforeStartingPlugin(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	wrapper := writeAttachStub(t, dir, argsFile)
	p := New("nul-fixture")
	if err := p.Init(context.Background(), volume.PluginConfig{BinaryPath: wrapper}); err != nil {
		t.Fatal(err)
	}
	_, err := p.Attach(context.Background(), &volume.AttachRequest{
		VolumeID: "vol-nul", PrivateData: "state-before\x00state-after", VolumeBaseDir: dir,
	})
	if err == nil || !strings.Contains(err.Error(), "NUL") || !strings.Contains(err.Error(), "vol-nul") || !strings.Contains(err.Error(), "nul-fixture") {
		t.Fatalf("expected contextual NUL error, got %v", err)
	}
	if strings.Contains(err.Error(), "state-before") {
		t.Fatalf("error must not echo state: %v", err)
	}
	if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
		t.Fatalf("plugin must not start: argv file stat = %v", err)
	}
}

func TestAttachClassifiesAbortedRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		cancel bool
	}{
		{name: "context cancelled", script: "exec sleep 30\n", cancel: true},
		{name: "unreadable success output", script: "printf 'not-json\\n'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plugin.sh")
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.script), 0o755); err != nil {
				t.Fatal(err)
			}
			p := New("abort")
			if err := p.Init(context.Background(), volume.PluginConfig{BinaryPath: path}); err != nil {
				t.Fatalf("Init: %v", err)
			}
			ctx := context.Background()
			if tc.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			_, err := p.Attach(ctx, &volume.AttachRequest{VolumeID: "vol-1", Driver: "abort"})
			if err == nil {
				t.Fatal("Attach succeeded")
			}
			var aborted *volume.AttachAbortedError
			if !strings.Contains(err.Error(), "abort") || !errors.As(err, &aborted) {
				t.Fatalf("Attach error = %v, want AttachAbortedError", err)
			}
		})
	}
}
