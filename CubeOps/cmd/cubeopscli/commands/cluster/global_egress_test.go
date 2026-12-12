// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urfave/cli"
)

func TestParseStrictReplaceSpecRejectsUnknownFields(t *testing.T) {
	// Valid JSON spec parses cleanly.
	req, err := parseStrictReplaceSpec([]byte(`{"deny_out":["10.0.0.0/8"],"allow_out":["10.96.0.10:53:udp"],"auto_allow_default_dns":true}`))
	if err != nil || req.DenyOut == nil || len(*req.DenyOut) != 1 || req.AllowOut == nil || len(*req.AllowOut) != 1 || req.AutoAllowDefaultDNS == nil || !*req.AutoAllowDefaultDNS {
		t.Fatalf("valid JSON spec failed: req=%+v err=%v", req, err)
	}

	// Valid YAML spec parses cleanly.
	reqY, err := parseStrictReplaceSpec([]byte("deny_out:\n  - 10.0.0.0/8\nallow_out: []\nauto_deny_node_local: false\n"))
	if err != nil || reqY.DenyOut == nil || len(*reqY.DenyOut) != 1 || reqY.AllowOut == nil || len(*reqY.AllowOut) != 0 || reqY.AutoDenyNodeLocal == nil || *reqY.AutoDenyNodeLocal {
		t.Fatalf("valid YAML spec failed: req=%+v err=%v", reqY, err)
	}

	// Feeding `get --json` output (contains unknown fields like "spec", "revision") MUST fail.
	getOutput := []byte(`{"spec":{"deny_out":["10.0.0.0/8"]},"revision":3,"spec_hash":"abc"}`)
	if _, err := parseStrictReplaceSpec(getOutput); err == nil {
		t.Fatal("expected parseStrictReplaceSpec to reject `get --json` output with unknown fields")
	}

	omitted, err := parseStrictReplaceSpec([]byte(`{"allow_out":["10.96.0.10:53:udp"]}`))
	if err != nil || omitted.DenyOut != nil {
		t.Fatalf("omitted deny_out must stay nil, got %+v err=%v", omitted, err)
	}
	cleared, err := parseStrictReplaceSpec([]byte(`{"deny_out":[]}`))
	if err != nil || cleared.DenyOut == nil || len(*cleared.DenyOut) != 0 {
		t.Fatalf("explicit empty deny_out must clear, got %+v err=%v", cleared, err)
	}
}

func TestGlobalEgressSetFootgunGuards(t *testing.T) {
	runSet := func(args ...string) error {
		app := cli.NewApp()
		app.Commands = []cli.Command{
			{
				Name: "set",
				Flags: append(globalEgressWriteFlags(),
					cli.StringFlag{Name: "file, f"},
					cli.StringSliceFlag{Name: "deny"},
					cli.BoolFlag{Name: "clear-deny"},
					cli.StringSliceFlag{Name: "allow"},
					cli.StringFlag{Name: "auto-allow-default-dns"},
					cli.StringFlag{Name: "auto-deny-node-local"},
				),
				Action: func(c *cli.Context) error {
					_, err := buildGlobalEgressSetRequest(c)
					return err
				},
			},
		}
		return app.Run(append([]string{"cli", "set"}, args...))
	}

	// 1) Omitting --deny without --clear-deny MUST fail (prevents silent wipe).
	if err := runSet("--auto-allow-default-dns=false"); err == nil {
		t.Fatal("expected set without --deny or --clear-deny to fail")
	}

	// 2) Explicit --clear-deny succeeds.
	if err := runSet("--clear-deny", "--auto-allow-default-dns=false"); err != nil {
		t.Fatalf("expected --clear-deny to succeed, got %v", err)
	}

	// 3) Combining --clear-deny and --deny fails.
	if err := runSet("--clear-deny", "--deny", "10.0.0.0/8"); err == nil {
		t.Fatal("expected --clear-deny + --deny to fail")
	}

	// 4) Combining --file with inline flags fails instead of silently ignoring flags.
	specFile := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(specFile, []byte(`{"deny_out":["10.0.0.0/8"],"allow_out":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSet("--file", specFile, "--allow", "10.96.0.10:53:udp"); err == nil {
		t.Fatal("expected --file combined with --allow to fail")
	}

	// 5) --file alone succeeds.
	if err := runSet("--file", specFile); err != nil {
		t.Fatalf("expected --file alone to succeed, got %v", err)
	}
}
