// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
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

func TestBuildGlobalEgressSetRequestAndClientRMW(t *testing.T) {
	t.Run("rejects empty invocation", func(t *testing.T) {
		if _, err := runBuildSetRequest(t, nil); err == nil {
			t.Fatal("expected error when no flags are provided")
		}
	})

	t.Run("toggles enabled and merges full PUT payload client-side", func(t *testing.T) {
		overrides, err := runBuildSetRequest(t, []string{"--enabled=true", "--revision", "3"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		current := &model.GlobalEgressPolicy{
			Revision: 3,
			Spec:     globalegress.DefaultSpec(),
		}
		merged := mergeGlobalEgressReplaceRequest(current, overrides)
		if merged.Revision == nil || *merged.Revision != 3 {
			t.Fatalf("Revision = %v, want 3", merged.Revision)
		}
		if merged.Enabled == nil || !*merged.Enabled {
			t.Fatalf("Enabled = %v, want true", merged.Enabled)
		}
		if merged.DenyOut == nil || len(*merged.DenyOut) != len(globalegress.DefaultDenyOutCIDRs) {
			t.Fatalf("expected merged DenyOut to keep current list, got %v", merged.DenyOut)
		}
		if merged.AllowOut == nil || merged.AutoAllowDefaultDNS == nil || merged.AutoDenyNodeLocal == nil {
			t.Fatalf("expected all fields populated in full PUT request: %+v", merged)
		}
	})

	t.Run("explicit clear-deny and clear-allow", func(t *testing.T) {
		overrides, err := runBuildSetRequest(t, []string{"--clear-deny", "--clear-allow"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		current := &model.GlobalEgressPolicy{
			Revision: 5,
			Spec:     globalegress.DefaultSpec(),
		}
		merged := mergeGlobalEgressReplaceRequest(current, overrides)
		if merged.Revision == nil || *merged.Revision != 5 {
			t.Fatalf("Revision = %v, want 5 from current", merged.Revision)
		}
		if merged.DenyOut == nil || len(*merged.DenyOut) != 0 {
			t.Fatalf("DenyOut = %v, want empty non-nil slice", merged.DenyOut)
		}
		if merged.AllowOut == nil || len(*merged.AllowOut) != 0 {
			t.Fatalf("AllowOut = %v, want empty non-nil slice", merged.AllowOut)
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

func TestBuildGlobalEgressGetViewComputesConvergence(t *testing.T) {
	policy := &model.GlobalEgressPolicy{
		Revision:  3,
		UpdatedBy: "alice",
		Spec:      globalegress.DefaultSpec(),
	}
	nodes := []model.NodeSnapshot{
		{NodeID: "n-synced", HostIP: "10.0.0.1", GlobalEgress: &model.GlobalEgressReport{AppliedRevision: 3, DenyCount: 16, AllowCount: 2}},
		{NodeID: "n-drifted", HostIP: "10.0.0.2", GlobalEgress: &model.GlobalEgressReport{AppliedRevision: 2, DenyCount: 16}},
		{NodeID: "n-err", HostIP: "10.0.0.3", GlobalEgress: &model.GlobalEgressReport{AppliedRevision: 3, LastError: "bpf full"}},
		{NodeID: "n-unknown", HostIP: "10.0.0.4"},
	}
	view := buildGlobalEgressGetView(policy, nodes)
	if view.SyncedCount != 1 || view.DriftedCount != 2 || view.UnknownCount != 1 {
		t.Fatalf("unexpected counts: synced=%d drifted=%d unknown=%d", view.SyncedCount, view.DriftedCount, view.UnknownCount)
	}
}
