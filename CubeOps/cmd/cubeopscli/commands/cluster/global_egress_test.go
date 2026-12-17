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

func TestConfigureDNSAndBootstrap(t *testing.T) {
	const staged = `common:
  # Platform resolvers
  default_dns_servers:
    - 119.29.29.29
  # Keep searches
  default_dns_searches: [svc.cluster.local]
host:
  scheduler_label: custom
`
	const installed = `common:
  default_dns_servers: [10.0.0.2, " ", 10.0.0.2]
  operator_allow_out: [10.1.0.0/16]
`
	for _, tc := range []struct {
		name     string
		upgrade  bool
		override []string
		want     []string
		grants   string
	}{
		{"package defaults", false, nil, []string{"119.29.29.29"}, "119.29.29.29:53:tcp,119.29.29.29:53:udp"},
		{"explicit", false, []string{" 9.9.9.9 ", "1.1.1.1", "9.9.9.9"}, []string{"9.9.9.9", "1.1.1.1"},
			"1.1.1.1:53:tcp,1.1.1.1:53:udp,9.9.9.9:53:tcp,9.9.9.9:53:udp"},
		{"preserve master", true, nil, []string{"10.0.0.2"}, "10.0.0.2:53:tcp,10.0.0.2:53:udp"},
		{"change on upgrade", true, []string{"1.1.1.1"}, []string{"1.1.1.1"},
			"1.1.1.1:53:tcp,1.1.1.1:53:udp,10.0.0.2:53:tcp,10.0.0.2:53:udp"},
		{"IPv6 only", false, []string{"2001:db8::1"}, []string{"2001:db8::1"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			defaults := filepath.Join(dir, "new.yaml")
			require.NoError(t, os.WriteFile(defaults, []byte(staged), 0600))
			var legacy string
			if tc.upgrade {
				legacy = filepath.Join(dir, "old.yaml")
				require.NoError(t, os.WriteFile(legacy, []byte(installed), 0600))
			}
			got, err := configureDNS(defaults, legacy, tc.override)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			cfg, err := readCubeletPolicy(defaults)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Common.DNS)
			data, err := os.ReadFile(defaults)
			require.NoError(t, err)
			for _, kept := range []string{"# Platform resolvers", "# Keep searches", "svc.cluster.local", "scheduler_label: custom"} {
				require.Contains(t, string(data), kept)
			}
			if tc.upgrade {
				old, err := os.ReadFile(legacy)
				require.NoError(t, err)
				require.Equal(t, installed, string(old))
			}
			grants, err := initialAllowOut(defaults, legacy, "")
			require.NoError(t, err)
			require.Equal(t, tc.grants, grants)
		})
	}
}

func TestConfigureDNSMissingAndEmptyLegacyList(t *testing.T) {
	dir := t.TempDir()
	defaults, legacy := filepath.Join(dir, "new.yaml"), filepath.Join(dir, "old.yaml")
	require.NoError(t, os.WriteFile(defaults, []byte("common:\n  default_dns_servers: [1.1.1.1]\n"), 0600))
	got, err := configureDNS(defaults, legacy, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"1.1.1.1"}, got)

	require.NoError(t, os.WriteFile(legacy, []byte("common:\n  default_dns_servers: []\n"), 0600))
	got, err = configureDNS(defaults, legacy, nil)
	require.NoError(t, err)
	require.Empty(t, got)
	grants, err := initialAllowOut(defaults, legacy, "")
	require.NoError(t, err)
	require.Empty(t, grants)
}

func TestConfigureDNSRejectsInvalidOverrideBeforeWriting(t *testing.T) {
	defaults := filepath.Join(t.TempDir(), "new.yaml")
	const original = "common:\n  default_dns_servers: [1.1.1.1]\n"
	require.NoError(t, os.WriteFile(defaults, []byte(original), 0600))
	for _, raw := range []string{"", " ", "dns.example.org", "1.1.1.1:53", "10.0.0.0/8", "1.1.1.1,,8.8.8.8", "fe80::1%eth0"} {
		app := cli.NewApp()
		app.Commands = []cli.Command{configureDNSCommand}
		err := app.Run([]string{"cubeopscli", "configure-dns", "--defaults", defaults, "--servers=" + raw})
		require.ErrorContains(t, err, "CUBE_SANDBOX_DNS_SERVERS", raw)
	}
	data, err := os.ReadFile(defaults)
	require.NoError(t, err)
	require.Equal(t, original, string(data))
}

func TestConfigureDeny(t *testing.T) {
	const staged = `common:
  # Keep comment
  global_egress_deny_enabled: false
host:
  scheduler_label: custom
`
	const installedTrue = "common:\n  global_egress_deny_enabled: true\n"
	const installedAbsent = "common:\n  default_dns_servers: [10.0.0.2]\n"
	boolPtr := func(v bool) *bool { return &v }

	for _, tc := range []struct {
		name      string
		legacyDoc string
		override  *bool
		want      bool
	}{
		{"fresh default false", "", nil, false},
		{"fresh explicit true", "", boolPtr(true), true},
		{"upgrade preserves legacy true", installedTrue, nil, true},
		{"upgrade without legacy key keeps false", installedAbsent, nil, false},
		{"upgrade explicit false wins", installedTrue, boolPtr(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			defaults := filepath.Join(dir, "new.yaml")
			require.NoError(t, os.WriteFile(defaults, []byte(staged), 0600))
			var legacy string
			if tc.legacyDoc != "" {
				legacy = filepath.Join(dir, "old.yaml")
				require.NoError(t, os.WriteFile(legacy, []byte(tc.legacyDoc), 0600))
			}
			got, err := configureDeny(defaults, legacy, tc.override)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			cfg, err := readCubeletPolicy(defaults)
			require.NoError(t, err)
			require.NotNil(t, cfg.Common.GlobalEgressDenyEnabled)
			require.Equal(t, tc.want, *cfg.Common.GlobalEgressDenyEnabled)
			data, err := os.ReadFile(defaults)
			require.NoError(t, err)
			require.Contains(t, string(data), "# Keep comment")
			require.Contains(t, string(data), "scheduler_label: custom")
		})
	}

	defaults := filepath.Join(t.TempDir(), "new.yaml")
	require.NoError(t, os.WriteFile(defaults, []byte(staged), 0600))
	for _, raw := range []string{"", " ", "1", "yes", "invalid"} {
		app := cli.NewApp()
		app.Commands = []cli.Command{configureDenyCommand}
		err := app.Run([]string{"cubeopscli", "configure-deny", "--defaults", defaults, "--enabled=" + raw})
		require.ErrorContains(t, err, "CUBELET_GLOBAL_EGRESS_DENY_ENABLED", raw)
	}
}

func TestInitialAllowOut(t *testing.T) {
	dir := t.TempDir()
	defaults, legacy := filepath.Join(dir, "new.yaml"), filepath.Join(dir, "old.yaml")
	require.NoError(t, os.WriteFile(defaults, []byte(`
common:
  default_dns_servers: [1.1.1.1]
  operator_allow_out: [10.3.0.0/16]
`), 0600))
	require.NoError(t, os.WriteFile(legacy, []byte(`
common:
  operator_allow_out: [
    "10.1.0.0/16", # do not expand this range
    '10.2.2.2/32'
  ]
  default_dns_servers:
    - 10.96.0.10
    - 2001:db8::1
    - 10.96.0.10
host:
  operator_allow_out: [10.4.0.0/16]
`), 0600))

	fresh, err := initialAllowOut(defaults, "", "")
	require.NoError(t, err)
	require.Equal(t, "1.1.1.1:53:tcp,1.1.1.1:53:udp", fresh)
	custom := "10.0.0.123:123:udp,1.1.1.1/32:53:TCP,10.0.0.80:443:tcp"
	withCustom, err := initialAllowOut(defaults, "", custom)
	require.NoError(t, err)
	require.Equal(t, fresh+",10.0.0.123:123:udp,10.0.0.80:443:tcp", withCustom)
	upgrade, err := initialAllowOut(defaults, legacy, custom+",10.1.0.0/16,192.0.2.1/32")
	require.NoError(t, err)
	require.Equal(t, withCustom+",10.1.0.0/16,10.96.0.10:53:tcp,10.96.0.10:53:udp,192.0.2.1/32", upgrade)
	retry, err := initialAllowOut(defaults, legacy, upgrade)
	require.NoError(t, err)
	require.Equal(t, upgrade, retry)

	// Legacy operator_allow_out stays node-local; it is not auto-imported into global allow_out.
	require.NoError(t, os.WriteFile(legacy, []byte("common:\n  operator_allow_out:\n    - 10.1.0.0/16\n"), 0600))
	noDNS, err := initialAllowOut(filepath.Join(dir, "missing"), legacy, "")
	require.NoError(t, err)
	require.Empty(t, noDNS)
}

func TestConfigureOperatorAllowOut(t *testing.T) {
	const staged = `common:
  # Keep comment
  default_dns_servers:
    - 119.29.29.29
host:
  scheduler_label: custom
`
	dir := t.TempDir()
	defaults := filepath.Join(dir, "new.yaml")
	legacy := filepath.Join(dir, "old.yaml")
	require.NoError(t, os.WriteFile(defaults, []byte(staged), 0600))

	// Fresh install does not add operator_allow_out to staged conf.yaml.
	got, err := configureOperatorAllowOut(defaults, "")
	require.NoError(t, err)
	require.Empty(t, got)
	data, err := os.ReadFile(defaults)
	require.NoError(t, err)
	require.Equal(t, staged, string(data))

	// Upgrade with empty legacy operator_allow_out also leaves staged conf.yaml clean.
	require.NoError(t, os.WriteFile(legacy, []byte("common:\n  operator_allow_out: []\n"), 0600))
	got, err = configureOperatorAllowOut(defaults, legacy)
	require.NoError(t, err)
	require.Empty(t, got)
	data, err = os.ReadFile(defaults)
	require.NoError(t, err)
	require.Equal(t, staged, string(data))

	// Upgrade preserves and canonicalizes legacy CIDRs under common: while keeping comments.
	require.NoError(t, os.WriteFile(legacy, []byte(`
common:
  operator_allow_out: [
    " 10.1.0.5/16 ", # normalized to network CIDR
    '10.2.2.2/32',
    "",
    10.1.0.0/16
  ]
host:
  operator_allow_out: [10.4.0.0/16]
`), 0600))
	got, err = configureOperatorAllowOut(defaults, legacy)
	require.NoError(t, err)
	require.Equal(t, []string{"10.1.0.0/16", "10.2.2.2/32"}, got)
	cfg, err := readCubeletPolicy(defaults)
	require.NoError(t, err)
	require.Equal(t, []string{"10.1.0.0/16", "10.2.2.2/32"}, cfg.Common.Operator)
	data, err = os.ReadFile(defaults)
	require.NoError(t, err)
	require.Contains(t, string(data), "# Keep comment")
	require.Contains(t, string(data), "scheduler_label: custom")

	// Invalid legacy CIDR fails before touching the staged config.
	require.NoError(t, os.WriteFile(defaults, []byte(staged), 0600))
	require.NoError(t, os.WriteFile(legacy, []byte("common:\n  operator_allow_out: [10.1.0.0/16, invalid]\n"), 0600))
	_, err = configureOperatorAllowOut(defaults, legacy)
	require.ErrorContains(t, err, "operator_allow_out")
	data, err = os.ReadFile(defaults)
	require.NoError(t, err)
	require.Equal(t, staged, string(data))

	// All three offline staged-config commands must compose cleanly on the real Cubelet conf.yaml,
	// and the packaged conf.yaml must not ship operator_allow_out by default.
	realRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Cubelet", "dynamicconf", "conf.yaml"))
	require.NoError(t, err)
	require.NotContains(t, string(realRaw), "operator_allow_out")
	realStaged := filepath.Join(dir, "real-conf.yaml")
	require.NoError(t, os.WriteFile(realStaged, realRaw, 0600))
	require.NoError(t, os.WriteFile(legacy, []byte("common:\n  operator_allow_out: [10.1.0.5/16]\n  default_dns_servers: [10.96.0.10]\n  global_egress_deny_enabled: true\n"), 0600))
	servers, err := configureDNS(realStaged, legacy, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"10.96.0.10"}, servers)
	enabled, err := configureDeny(realStaged, legacy, nil)
	require.NoError(t, err)
	require.True(t, enabled)
	opCIDRs, err := configureOperatorAllowOut(realStaged, legacy)
	require.NoError(t, err)
	require.Equal(t, []string{"10.1.0.0/16"}, opCIDRs)
	parsed, err := readCubeletPolicy(realStaged)
	require.NoError(t, err)
	require.Equal(t, []string{"10.96.0.10"}, parsed.Common.DNS)
	require.NotNil(t, parsed.Common.GlobalEgressDenyEnabled)
	require.True(t, *parsed.Common.GlobalEgressDenyEnabled)
	require.Equal(t, []string{"10.1.0.0/16"}, parsed.Common.Operator)
	outRaw, err := os.ReadFile(realStaged)
	require.NoError(t, err)
	require.Contains(t, string(outRaw), "meta_server_config:")
}

func globalEgressSetFlags(t *testing.T) []cli.Flag {
	t.Helper()
	for _, sc := range globalEgressCommand.Subcommands {
		if sc.Name == "set" {
			return sc.Flags
		}
	}
	t.Fatal("missing global-egress set command")
	return nil
}

func runBuildSetRequest(t *testing.T, args []string) (model.GlobalEgressReplaceRequest, error) {
	t.Helper()
	var got model.GlobalEgressReplaceRequest
	var gotErr error
	app := cli.NewApp()
	app.Commands = []cli.Command{
		{
			Name:  "set",
			Flags: globalEgressSetFlags(t),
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

	t.Run("replaces allow_out and merges full PUT payload client-side", func(t *testing.T) {
		overrides, err := runBuildSetRequest(t, []string{"--allow", "10.0.0.5:443:tcp", "--revision", "3"})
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
		if merged.DenyOut == nil || len(*merged.DenyOut) != len(globalegress.DefaultDenyOutCIDRs) {
			t.Fatalf("expected merged DenyOut to keep current list, got %v", merged.DenyOut)
		}
		if merged.AllowOut == nil || len(*merged.AllowOut) != 1 || (*merged.AllowOut)[0] != "10.0.0.5:443:tcp" {
			t.Fatalf("expected merged AllowOut populated in full PUT request: %+v", merged)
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
		if err := os.WriteFile(path, []byte("deny_out:\n  - 10.0.0.0/8\nallow_out:\n  - 10.0.0.5:443:tcp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		req, err := runBuildSetRequest(t, []string{"--file", path, "--revision", "7"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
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
		if _, err := runBuildSetRequest(t, []string{"--file", path, "--clear-deny"}); err == nil {
			t.Fatal("expected error when combining --file and --clear-deny")
		}
	})
}

func TestGlobalEgressSetWarnsOnStderr(t *testing.T) {
	current := model.GlobalEgressPolicy{
		Revision: 5,
		Spec: globalegress.Spec{
			DenyOut:  []string{"10.0.0.0/8"},
			AllowOut: []string{"10.0.0.1:53:udp", "10.0.0.1:53:tcp", "10.0.0.2:443:tcp"},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSONBody(t, w, current)
			return
		}
		assert.Equal(t, http.MethodPut, r.Method)
		var body model.GlobalEgressReplaceRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, &current.Revision, body.Revision)
		spec, err := body.SpecInput.ValidateAndNormalize()
		assert.NoError(t, err)
		assert.Equal(t, current.Spec.DenyOut, spec.DenyOut)
		writeJSONBody(t, w, model.GlobalEgressPolicy{Spec: spec, Revision: 6})
	}))
	defer srv.Close()
	host, port := hostPort(t, srv)
	path := filepath.Join(t.TempDir(), "spec.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"allow_out":["10.0.0.1/32:53:UDP","192.168.1.1/0"]}`), 0o600))
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"file", []string{"--file", path}, []string{"0.0.0.0/0", "DNS", "10.0.0.1:53:tcp"}},
		{"inline", []string{"--allow", "0.0.0.0/0"}, []string{"0.0.0.0/0", "DNS", "10.0.0.1:53:tcp", "10.0.0.1:53:udp"}},
		{"clear", []string{"--clear-allow"}, []string{"DNS", "10.0.0.1:53:tcp", "10.0.0.1:53:udp"}},
		{"unchanged", []string{"--deny", "10.0.0.0/8"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newContext(t, globalEgressSetFlags(t), host, port, append(tc.args, "--json"))
			stderr, err := os.CreateTemp(t.TempDir(), "stderr")
			require.NoError(t, err)
			old := os.Stderr
			os.Stderr = stderr
			defer func() { os.Stderr = old }()
			out := captureStdout(t, func() { err = globalEgressSetAction(ctx) })
			require.NoError(t, err)
			require.NoError(t, stderr.Close())
			require.True(t, json.Valid([]byte(out)), out)
			warnings, err := os.ReadFile(stderr.Name())
			require.NoError(t, err)
			for _, text := range tc.want {
				assert.Contains(t, string(warnings), text)
			}
			assert.NotContains(t, string(warnings), "10.0.0.2:443:tcp")
			if tc.name == "file" {
				assert.NotContains(t, string(warnings), "10.0.0.1:53:udp")
			}
			if tc.name == "unchanged" {
				assert.Empty(t, warnings)
			}
		})
	}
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
				DenyEnabled:     true,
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
		DenyEnabled:     true,
		DenyCount:       16,
		AllowCount:      3,
	}, got.Nodes[0])
	assert.Equal(t, globalEgressNodeConvergence{
		NodeID:          "node-b",
		HostIP:          "10.0.0.12",
		Status:          "drifted",
		AppliedRevision: 4,
		DenyEnabled:     false,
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
	assert.Contains(t, tableOut, "revision: 5  updated_by: ops-admin")
	assert.Contains(t, tableOut, "DENY_ENABLED")
	assert.Contains(t, tableOut, "nodes: synced=1 drifted=1 unknown=1")
	assert.Contains(t, tableOut, "node-a")
	assert.Contains(t, tableOut, "10.0.0.11")
	assert.Contains(t, tableOut, "synced")
	assert.Contains(t, tableOut, "node-b")
	assert.Contains(t, tableOut, "drifted")
	assert.Contains(t, tableOut, "node-c")
	assert.Contains(t, tableOut, "unknown")
}
