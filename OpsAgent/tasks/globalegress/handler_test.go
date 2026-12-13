// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package globalegress

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

type fakePuller struct {
	pf  *globalegress.PolicyFile
	err error
}

func (f *fakePuller) PullGlobalEgressPolicy(_ context.Context) (*globalegress.PolicyFile, error) {
	return f.pf, f.err
}

func TestDomainPullOnlyMetadata(t *testing.T) {
	dir := t.TempDir()
	d := New(filepath.Join(dir, "conf.yaml"), 10*time.Second, &fakePuller{})
	if len(d.Routes()) != 0 {
		t.Fatalf("expected no HTTP routes for pull-only globalegress domain, got %v", d.Routes())
	}
	if d.ReconcileInterval() != 10*time.Second {
		t.Fatalf("ReconcileInterval() = %v, want 10s", d.ReconcileInterval())
	}
	wantPath := filepath.Join(dir, globalegress.PolicyFileName)
	if d.PolicyPath() != wantPath {
		t.Fatalf("PolicyPath() = %q, want %q", d.PolicyPath(), wantPath)
	}
}

func TestReconcileWriteIdempotentSelfHealAndRejectInvalid(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "conf.yaml")
	spec := globalegress.Spec{
		Enabled:             true,
		DenyOut:             []string{"10.0.0.1/8", "169.254.169.254/32"},
		AllowOut:            []string{"10.96.0.10:53:UDP"},
		AutoAllowDefaultDNS: true,
		AutoDenyNodeLocal:   true,
	}
	puller := &fakePuller{
		pf: &globalegress.PolicyFile{Revision: 2, Spec: spec},
	}
	d := New(confPath, 10*time.Second, puller)

	// 1. First reconcile creates dynamicconf/global-egress.json with normalized entries.
	d.Reconcile(context.Background())
	raw, err := os.ReadFile(d.PolicyPath())
	if err != nil {
		t.Fatalf("read policy file after first reconcile: %v", err)
	}
	pf, err := globalegress.ParsePolicyFile(raw)
	if err != nil {
		t.Fatalf("parse written policy file: %v", err)
	}
	if pf.Revision != 2 || !pf.Spec.Enabled || pf.Spec.DenyOut[0] != "10.0.0.0/8" || pf.Spec.AllowOut[0] != "10.96.0.10:53:udp" {
		t.Fatalf("unexpected written policy file: %+v", pf)
	}

	// 2. Second reconcile with identical policy is a no-op (mtime unchanged).
	past := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(d.PolicyPath(), past, past); err != nil {
		t.Fatal(err)
	}
	d.Reconcile(context.Background())
	info, err := os.Stat(d.PolicyPath())
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("expected no disk write on idempotent reconcile; mtime changed from %v to %v", past, info.ModTime())
	}

	// 3. Enabled=false toggle updates the file cleanly while preserving rules.
	disabled := spec
	disabled.Enabled = false
	puller.pf = &globalegress.PolicyFile{Revision: 3, Spec: disabled}
	d.Reconcile(context.Background())
	raw, err = os.ReadFile(d.PolicyPath())
	if err != nil {
		t.Fatal(err)
	}
	pf, err = globalegress.ParsePolicyFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if pf.Revision != 3 || pf.Spec.Enabled || len(pf.Spec.DenyOut) != 2 {
		t.Fatalf("expected rev=3 enabled=false with preserved deny_out, got %+v", pf)
	}

	// 4. Local file corruption is self-healed on next reconcile.
	if err := os.WriteFile(d.PolicyPath(), []byte("{truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.Reconcile(context.Background())
	raw, err = os.ReadFile(d.PolicyPath())
	if err != nil {
		t.Fatal(err)
	}
	pf, err = globalegress.ParsePolicyFile(raw)
	if err != nil || pf.Revision != 3 {
		t.Fatalf("expected self-heal to rev=3, got pf=%+v err=%v", pf, err)
	}

	// 5. Invalid upstream spec is rejected and preserves last good file.
	puller.pf = &globalegress.PolicyFile{
		Revision: 4,
		Spec:     globalegress.Spec{Enabled: true, DenyOut: []string{"not-a-cidr"}},
	}
	d.Reconcile(context.Background())
	raw, err = os.ReadFile(d.PolicyPath())
	if err != nil {
		t.Fatal(err)
	}
	pf, err = globalegress.ParsePolicyFile(raw)
	if err != nil || pf.Revision != 3 {
		t.Fatalf("invalid upstream spec must not overwrite last good policy, got pf=%+v err=%v", pf, err)
	}

	// 5b. Non-positive revision is rejected and preserves last good file.
	puller.pf = &globalegress.PolicyFile{
		Revision: 0,
		Spec:     globalegress.DefaultSpec(),
	}
	d.Reconcile(context.Background())
	raw, err = os.ReadFile(d.PolicyPath())
	if err != nil {
		t.Fatal(err)
	}
	pf, err = globalegress.ParsePolicyFile(raw)
	if err != nil || pf.Revision != 3 {
		t.Fatalf("zero revision must not overwrite last good policy, got pf=%+v err=%v", pf, err)
	}

	// 6. Upstream transport error is ignored without disturbing local file.
	puller.err = errors.New("connection refused")
	d.Reconcile(context.Background())
	if _, err := os.Stat(d.PolicyPath()); err != nil {
		t.Fatalf("local policy file must remain intact on upstream error: %v", err)
	}
}
