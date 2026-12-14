// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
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
	nodes := []*model.SchedulerNode{
		{InsID: "n-synced", IP: "10.0.0.1", GlobalEgress: &model.GlobalEgressReport{AppliedRevision: 3, DenyCount: 16, AllowCount: 2}},
		{InsID: "n-drifted", IP: "10.0.0.2", GlobalEgress: &model.GlobalEgressReport{AppliedRevision: 2, DenyCount: 16}},
		{InsID: "n-err", IP: "10.0.0.3", GlobalEgress: &model.GlobalEgressReport{AppliedRevision: 3, LastError: "bpf full"}},
		{InsID: "n-unknown", IP: "10.0.0.4"},
	}
	view := buildGlobalEgressGetView(policy, nodes)
	if view.SyncedCount != 1 || view.DriftedCount != 2 || view.UnknownCount != 1 {
		t.Fatalf("unexpected counts: synced=%d drifted=%d unknown=%d", view.SyncedCount, view.DriftedCount, view.UnknownCount)
	}
}

func TestGlobalEgressGetAction_DecodesSchedulerNodesFromInternalEndpoint(t *testing.T) {
	policy := model.GlobalEgressPolicy{
		Revision:  5,
		UpdatedBy: "ops-admin",
		Spec:      globalegress.DefaultSpec(),
	}
	// Encode the exact wire shape served by GET /internal/v1/nodes (service.ToSchedulerNode).
	snaps := []*model.NodeSnapshot{
		{
			NodeID: "node-b",
			HostIP: "10.0.0.12",
			GlobalEgress: &model.GlobalEgressReport{
				AppliedRevision: 4,
				DenyCount:       14,
				AllowCount:      2,
			},
		},
		{
			NodeID: "node-a",
			HostIP: "10.0.0.11",
			GlobalEgress: &model.GlobalEgressReport{
				AppliedRevision: 5,
				DenyCount:       16,
				AllowCount:      3,
			},
		},
		{
			NodeID: "node-c",
			HostIP: "10.0.0.13",
		},
	}
	wireNodes := make([]*model.SchedulerNode, 0, len(snaps))
	for _, s := range snaps {
		wireNodes = append(wireNodes, service.ToSchedulerNode(s))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		switch r.URL.Path {
		case "/internal/v1/cluster/network/global-egress-policy":
			writeJSONBody(t, w, policy)
		case "/internal/v1/nodes":
			writeJSONBody(t, w, wireNodes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host, port := hostPort(t, srv)

	// 1. JSON output preserves node_id, host_ip, and convergence statuses.
	jsonCtx := newContext(t, []cli.Flag{cli.BoolFlag{Name: "json"}}, host, port, []string{"--json"})
	var jsonErr error
	jsonOut := captureStdout(t, func() { jsonErr = globalEgressGetAction(jsonCtx) })
	require.NoError(t, jsonErr)

	var got globalEgressGetView
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	assert.Equal(t, int64(5), got.Revision)
	assert.Equal(t, 1, got.SyncedCount)
	assert.Equal(t, 1, got.DriftedCount)
	assert.Equal(t, 1, got.UnknownCount)
	require.Len(t, got.Nodes, 3)

	assert.Equal(t, globalEgressNodeConvergence{
		NodeID:          "node-a",
		HostIP:          "10.0.0.11",
		Status:          "synced",
		AppliedRevision: 5,
		DenyCount:       16,
		AllowCount:      3,
	}, got.Nodes[0])
	assert.Equal(t, globalEgressNodeConvergence{
		NodeID:          "node-b",
		HostIP:          "10.0.0.12",
		Status:          "drifted",
		AppliedRevision: 4,
		DenyCount:       14,
		AllowCount:      2,
	}, got.Nodes[1])
	assert.Equal(t, globalEgressNodeConvergence{
		NodeID: "node-c",
		HostIP: "10.0.0.13",
		Status: "unknown",
	}, got.Nodes[2])

	// 2. Table output also shows node identities and statuses.
	tableCtx := newContext(t, []cli.Flag{cli.BoolFlag{Name: "json"}}, host, port, nil)
	var tableErr error
	tableOut := captureStdout(t, func() { tableErr = globalEgressGetAction(tableCtx) })
	require.NoError(t, tableErr)
	assert.Contains(t, tableOut, "nodes: synced=1 drifted=1 unknown=1")
	assert.Contains(t, tableOut, "node-a")
	assert.Contains(t, tableOut, "10.0.0.11")
	assert.Contains(t, tableOut, "synced")
	assert.Contains(t, tableOut, "node-b")
	assert.Contains(t, tableOut, "drifted")
	assert.Contains(t, tableOut, "node-c")
	assert.Contains(t, tableOut, "unknown")
}
