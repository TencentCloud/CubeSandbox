// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/urfave/cli"
)

func runBuildSetRequest(t *testing.T, args []string) (model.GlobalEgressReplaceRequest, error) {
	t.Helper()
	var got model.GlobalEgressReplaceRequest
	var gotErr error
	var setCmd cli.Command
	for _, sc := range globalEgressCommand.Subcommands {
		if sc.Name == "set" {
			setCmd = sc
			break
		}
	}
	app := cli.NewApp()
	app.Commands = []cli.Command{
		{
			Name:  "set",
			Flags: setCmd.Flags,
			Action: func(c *cli.Context) error {
				got, gotErr = buildGlobalEgressSetRequest(c)
				return nil
			},
		},
	}
	if err := app.Run(append([]string{"cubeopscli", "set"}, args...)); err != nil {
		t.Fatalf("app.Run: %v", err)
	}
	return got, gotErr
}

func TestBuildGlobalEgressSetRequest(t *testing.T) {
	t.Run("rejects empty invocation", func(t *testing.T) {
		if _, err := runBuildSetRequest(t, nil); err == nil {
			t.Fatal("expected error when no flags are provided")
		}
	})

	t.Run("toggles enabled without touching deny_out", func(t *testing.T) {
		req, err := runBuildSetRequest(t, []string{"--enabled=false", "--revision", "3"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.Enabled == nil || *req.Enabled {
			t.Fatalf("Enabled = %v, want false", req.Enabled)
		}
		if req.DenyOut != nil || req.AllowOut != nil {
			t.Fatalf("expected nil DenyOut/AllowOut to preserve stored lists, got deny=%v allow=%v", req.DenyOut, req.AllowOut)
		}
		if req.Revision == nil || *req.Revision != 3 {
			t.Fatalf("Revision = %v, want 3", req.Revision)
		}
	})

	t.Run("explicit clear-deny and clear-allow", func(t *testing.T) {
		req, err := runBuildSetRequest(t, []string{"--clear-deny", "--clear-allow"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.DenyOut == nil || len(*req.DenyOut) != 0 {
			t.Fatalf("DenyOut = %v, want empty non-nil slice", req.DenyOut)
		}
		if req.AllowOut == nil || len(*req.AllowOut) != 0 {
			t.Fatalf("AllowOut = %v, want empty non-nil slice", req.AllowOut)
		}
	})

	t.Run("rejects conflicting deny and clear-deny", func(t *testing.T) {
		if _, err := runBuildSetRequest(t, []string{"--deny", "10.0.0.0/8", "--clear-deny"}); err == nil {
			t.Fatal("expected error when combining --deny and --clear-deny")
		}
	})

	t.Run("rejects unknown fields in spec file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "get-output.json")
		if err := os.WriteFile(path, []byte(`{"spec":{"deny_out":["10.0.0.0/8"]},"revision":1}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := runBuildSetRequest(t, []string{"--file", path}); err == nil {
			t.Fatal("expected strict decode error for wrapped get --json output")
		}
	})

	t.Run("accepts valid YAML spec file with --revision override", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "spec.yaml")
		if err := os.WriteFile(path, []byte("enabled: true\ndeny_out:\n  - 10.0.0.0/8\nallow_out:\n  - 10.0.0.5:443:tcp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		req, err := runBuildSetRequest(t, []string{"--file", path, "--revision", "7"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.Enabled == nil || !*req.Enabled {
			t.Fatalf("Enabled = %v, want true", req.Enabled)
		}
		if req.DenyOut == nil || len(*req.DenyOut) != 1 || (*req.DenyOut)[0] != "10.0.0.0/8" {
			t.Fatalf("DenyOut = %v", req.DenyOut)
		}
		if req.Revision == nil || *req.Revision != 7 {
			t.Fatalf("Revision = %v, want 7", req.Revision)
		}
	})

	t.Run("rejects file combined with inline spec flags", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "spec.json")
		if err := os.WriteFile(path, []byte(`{"deny_out":["10.0.0.0/8"]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := runBuildSetRequest(t, []string{"--file", path, "--enabled=false"}); err == nil {
			t.Fatal("expected error when combining --file and --enabled")
		}
	})
}
