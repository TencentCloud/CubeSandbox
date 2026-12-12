package service_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

func denyList(items ...string) *[]string {
	cp := append([]string(nil), items...)
	return &cp
}

func allowList(items ...string) *[]string {
	return denyList(items...)
}

func TestGlobalEgressBootstrapPreservesRuntime(t *testing.T) {
	svc, fs, fp := newQuotaTestService(t)
	ctx := context.Background()

	// 1. Fresh bootstrap seeds defaults with source="bootstrap", revision=1.
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{
		AllowOut: []string{"10.96.0.10:53:udp"},
	}); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	view, err := svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatalf("GetGlobalEgressView: %v", err)
	}
	if view.Source != model.GlobalEgressSourceBootstrap || view.Revision != 1 {
		t.Fatalf("after seed: source=%q rev=%d", view.Source, view.Revision)
	}
	if !slices.Contains(view.Spec.AllowOut, "10.96.0.10:53:udp") || len(view.Spec.DenyOut) != len(model.DefaultGlobalDenyOutCIDRs) {
		t.Fatalf("unexpected seeded spec: %+v", view.Spec)
	}

	// 2. While still source="bootstrap", updated deploy config updates row and bumps revision.
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{
		AllowOut: []string{"10.96.0.10:53:udp", "10.20.0.5:443:tcp"},
	}); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	view2, _ := svc.GetGlobalEgressView(ctx)
	if view2.Revision != 2 || !slices.Contains(view2.Spec.AllowOut, "10.20.0.5:443:tcp") {
		t.Fatalf("bootstrap update failed: %+v", view2)
	}

	// 3. Runtime edit flips source="runtime" and fans out to registered nodes.
	fs.regs["node-1"] = &store.NodeRegistration{NodeID: "node-1", HostIP: "10.0.0.11"}
	fs.regs["node-2"] = &store.NodeRegistration{NodeID: "node-2", HostIP: "10.0.0.12"}
	patched, prop, err := svc.PatchGlobalEgressPolicy(ctx, &model.GlobalEgressPatchRequest{
		AddAllowOut:    []string{"10.30.0.5:icmp"},
		RemoveAllowOut: []string{"10.20.0.5:443:tcp"},
	}, "alice")
	if err != nil {
		t.Fatalf("PatchGlobalEgressPolicy: %v", err)
	}
	if patched.Source != model.GlobalEgressSourceRuntime || patched.Revision != 3 || patched.UpdatedBy != "alice" {
		t.Fatalf("unexpected patched view: %+v", patched)
	}
	if prop.Total != 2 || prop.Pushed != 2 || prop.Failed != 0 || len(fp.globalEgressReqs) != 2 {
		t.Fatalf("unexpected propagation: %+v pushCalls=%d", prop, len(fp.globalEgressReqs))
	}

	// 4. Subsequent bootstrap (e.g. Helm upgrade) MUST NOT overwrite source="runtime"!
	empty := []string{}
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{
		DenyOut:  &empty,
		AllowOut: []string{"10.99.0.0/16"},
	}); err != nil {
		t.Fatalf("bootstrap after runtime edit: %v", err)
	}
	afterUpgrade, _ := svc.GetGlobalEgressView(ctx)
	if afterUpgrade.Source != model.GlobalEgressSourceRuntime || afterUpgrade.Revision != 3 ||
		!slices.Contains(afterUpgrade.Spec.AllowOut, "10.30.0.5:icmp") ||
		slices.Contains(afterUpgrade.Spec.AllowOut, "10.99.0.0/16") {
		t.Fatalf("upgrade clobbered runtime policy: %+v", afterUpgrade)
	}
}

func TestGlobalEgressConvergenceHistoryAndValidation(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()

	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); err != nil {
		t.Fatalf("BootstrapClusterGlobalEgressPolicy: %v", err)
	}

	// Validation rejects bare IPv4 in deny_out and domain in allow_out.
	if _, _, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		DenyOut: denyList("10.0.0.1"),
	}, "alice"); !errors.Is(err, service.ErrGlobalEgressValidation) {
		t.Fatalf("expected ErrGlobalEgressValidation for bare IP deny, got %v", err)
	}
	if _, _, err := svc.PatchGlobalEgressPolicy(ctx, &model.GlobalEgressPatchRequest{
		AddAllowOut: []string{"api.example.com:443:tcp"},
	}, "alice"); !errors.Is(err, service.ErrGlobalEgressValidation) {
		t.Fatalf("expected ErrGlobalEgressValidation for domain allow, got %v", err)
	}

	// Register 3 nodes: one synced, one drifted, one unknown.
	yes := true
	view, _, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		DenyOut:             denyList("10.0.0.0/8", "169.254.0.0/16"),
		AllowOut:            allowList("10.96.0.10:53:udp"),
		AutoAllowDefaultDNS: &yes,
		AutoDenyNodeLocal:   &yes,
	}, "bob")
	if err != nil {
		t.Fatalf("ReplaceGlobalEgressPolicy: %v", err)
	}
	fs.regs["n-synced"] = &store.NodeRegistration{
		NodeID:                 "n-synced",
		HostIP:                 "10.0.0.1",
		GlobalEgressHash:       view.SpecHash,
		GlobalEgressDenyCount:  5,
		GlobalEgressAllowCount: 3,
	}
	fs.regs["n-drifted"] = &store.NodeRegistration{
		NodeID:           "n-drifted",
		HostIP:           "10.0.0.2",
		GlobalEgressHash: "deadbeef",
	}
	fs.regs["n-unknown"] = &store.NodeRegistration{
		NodeID: "n-unknown",
		HostIP: "10.0.0.3",
	}

	v2, err := svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatalf("GetGlobalEgressView: %v", err)
	}
	if v2.SyncedCount != 1 || v2.DriftedCount != 1 || v2.UnknownCount != 1 {
		t.Fatalf("convergence counts = synced:%d drifted:%d unknown:%d, want 1/1/1",
			v2.SyncedCount, v2.DriftedCount, v2.UnknownCount)
	}

	// Heartbeat from n-drifted with matching SpecHash transitions it to synced!
	if _, err := svc.UpdateNodeStatus(ctx, "n-drifted", &model.UpdateNodeStatusRequest{
		HeartbeatTime: time.Now(),
		GlobalEgress: &model.GlobalEgressReport{
			SpecHash:   view.SpecHash,
			DenyCount:  5,
			AllowCount: 3,
		},
	}); err != nil {
		t.Fatalf("UpdateNodeStatus: %v", err)
	}
	v3, _ := svc.GetGlobalEgressView(ctx)
	if v3.SyncedCount != 2 || v3.DriftedCount != 0 {
		t.Fatalf("expected n-drifted to converge to synced, got synced=%d drifted=%d", v3.SyncedCount, v3.DriftedCount)
	}

	// Reset defaults restores all 14 RFC 6890 CIDRs and empties allow_out.
	resetView, _, err := svc.ResetGlobalEgressPolicy(ctx, "carol")
	if err != nil {
		t.Fatalf("ResetGlobalEgressPolicy: %v", err)
	}
	if len(resetView.Spec.DenyOut) != len(model.DefaultGlobalDenyOutCIDRs) || len(resetView.Spec.AllowOut) != 0 {
		t.Fatalf("reset spec mismatch: %+v", resetView.Spec)
	}

	// Pull spec for ops-agent returns managed=true and latest revision.
	pull, err := svc.GetOpsAgentGlobalEgressSpec(ctx, "n-synced")
	if err != nil || !pull.Managed || pull.Revision != resetView.Revision || pull.SpecHash != resetView.SpecHash {
		t.Fatalf("unexpected pull spec: %+v err=%v", pull, err)
	}

	// Audit history contains both replace and reset records.
	hist, err := svc.ListGlobalEgressHistory(ctx, 10)
	if err != nil || len(hist) != 2 {
		t.Fatalf("expected 2 audit entries, got len=%d err=%v", len(hist), err)
	}

	// Re-registering a previously synced node without GlobalEgress (e.g.
	// downgraded cubelet) must clear stale hash instead of falsely reporting synced.
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "n-synced",
		HostIP: "10.0.0.1",
	}); err != nil {
		t.Fatalf("RegisterNode(downgraded): %v", err)
	}
	if fs.regs["n-synced"].GlobalEgressHash != "" {
		t.Fatalf("expected stale GlobalEgressHash cleared on non-reporting register, got %q", fs.regs["n-synced"].GlobalEgressHash)
	}
}

func TestGlobalEgressValidationStrictAndCASAndDriftedError(t *testing.T) {
	svc, fs, fp := newQuotaTestService(t)
	ctx := context.Background()
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	// Reject IPv4-mapped IPv6, /0 allow, leading-zero/+ ports, and >512 entries.
	for _, badDeny := range []string{"::ffff:10.0.0.0/104", "fe80::/10", "10.0.0.1"} {
		if _, _, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
			DenyOut: denyList(badDeny),
		}, "alice"); !errors.Is(err, service.ErrGlobalEgressValidation) {
			t.Fatalf("expected validation error for deny %q, got %v", badDeny, err)
		}
	}
	for _, badAllow := range []string{"0.0.0.0/0", "::ffff:10.0.0.0/104", "10.0.0.1:080:tcp", "10.0.0.1:+80:tcp", "10.0.0.1: 80 :tcp"} {
		if _, _, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
			AllowOut: allowList(badAllow),
		}, "alice"); !errors.Is(err, service.ErrGlobalEgressValidation) {
			t.Fatalf("expected validation error for allow %q, got %v", badAllow, err)
		}
	}
	tooMany := make([]string, model.MaxGlobalEgressPolicyEntries+1)
	for i := range tooMany {
		tooMany[i] = "10.0.0.0/24"
	}
	if _, _, err := svc.PatchGlobalEgressPolicy(ctx, &model.GlobalEgressPatchRequest{
		AddDenyOut: tooMany,
	}, "alice"); !errors.Is(err, service.ErrGlobalEgressValidation) {
		t.Fatalf("expected validation error for >512 patch list, got %v", err)
	}

	// Matching SpecHash with non-empty LastError must report status="drifted".
	v, err := svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	fs.regs["n-err"] = &store.NodeRegistration{
		NodeID:                "n-err",
		HostIP:                "", // also tests Skipped during fan-out
		GlobalEgressHash:      v.SpecHash,
		GlobalEgressLastError: "bpf map sync failed",
	}
	vErr, _ := svc.GetGlobalEgressView(ctx)
	if vErr.DriftedCount != 1 || vErr.SyncedCount != 0 {
		t.Fatalf("expected matching hash with LastError to be drifted, got synced=%d drifted=%d", vErr.SyncedCount, vErr.DriftedCount)
	}

	// Fan-out Skipped (empty HostIP) and Failed (pusher error) accounting.
	fs.regs["n-fail"] = &store.NodeRegistration{NodeID: "n-fail", HostIP: "10.0.0.99"}
	fp.err = errors.New("connection refused")
	_, prop, err := svc.PatchGlobalEgressPolicy(ctx, &model.GlobalEgressPatchRequest{
		AddAllowOut: []string{"10.96.0.10:53:udp"},
	}, "alice")
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if prop.Total != 2 || prop.Skipped != 1 || prop.Failed != 1 || prop.Pushed != 0 {
		t.Fatalf("unexpected propagation counts: %+v", prop)
	}

	// UTF-8 rune truncation on LastError must not break multi-byte characters.
	longUTF8 := ""
	for i := 0; i < 600; i++ {
		longUTF8 += "中"
	}
	if _, err := svc.UpdateNodeStatus(ctx, "n-err", &model.UpdateNodeStatusRequest{
		HeartbeatTime: time.Now(),
		GlobalEgress: &model.GlobalEgressReport{
			SpecHash:  v.SpecHash,
			LastError: longUTF8,
		},
	}); err != nil {
		t.Fatalf("UpdateNodeStatus UTF-8: %v", err)
	}
	if len([]rune(fs.regs["n-err"].GlobalEgressLastError)) != 512 {
		t.Fatalf("expected 512 runes, got %d", len([]rune(fs.regs["n-err"].GlobalEgressLastError)))
	}
	if _, err := svc.UpdateNodeStatus(ctx, "n-err", &model.UpdateNodeStatusRequest{
		HeartbeatTime: time.Now(),
		GlobalEgress: &model.GlobalEgressReport{
			SpecHash:  v.SpecHash,
			LastError: "line1\r\nline2",
		},
	}); err != nil {
		t.Fatalf("UpdateNodeStatus control chars: %v", err)
	}
	if fs.regs["n-err"].GlobalEgressLastError != "line1line2" {
		t.Fatalf("LastError = %q, want control characters removed", fs.regs["n-err"].GlobalEgressLastError)
	}

	kept, _, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		AllowOut: allowList("10.96.0.10:53:udp"),
	}, "alice")
	if err != nil {
		t.Fatalf("replace without deny_out: %v", err)
	}
	if len(kept.Spec.DenyOut) != len(model.DefaultGlobalDenyOutCIDRs) || !slices.Contains(kept.Spec.AllowOut, "10.96.0.10:53:udp") {
		t.Fatalf("omitted deny_out must keep the current denylist, got deny=%v allow=%v", kept.Spec.DenyOut, kept.Spec.AllowOut)
	}
	keptDeny, _, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		DenyOut: denyList("10.0.0.0/8"),
	}, "alice")
	if err != nil {
		t.Fatalf("replace without allow_out: %v", err)
	}
	if !slices.Contains(keptDeny.Spec.AllowOut, "10.96.0.10:53:udp") || !slices.Contains(keptDeny.Spec.DenyOut, "10.0.0.0/8") {
		t.Fatalf("omitted allow_out must keep current exemptions, got deny=%v allow=%v", keptDeny.Spec.DenyOut, keptDeny.Spec.AllowOut)
	}

	// Revision CAS conflict returns ErrGlobalEgressRevisionConflict.
	fs.globalEgressPolicy.Revision = 99
	ok, err := fs.UpdateClusterGlobalEgressPolicyIfRevision(ctx, &store.ClusterGlobalEgressPolicy{}, 1)
	if err != nil || ok {
		t.Fatalf("expected CAS miss on stale revision, got ok=%v err=%v", ok, err)
	}

	// Golden cross-module SHA-256 vector (must match Cubelet/pkg/config.ComputeGlobalEgressSpecHash).
	goldenHash, err := model.ComputeGlobalEgressSpecHash(model.GlobalEgressSpec{
		DenyOut:             []string{"169.254.0.0/16", "10.0.0.1/8"},
		AllowOut:            []string{"10.96.0.10/32:53:UDP", "10.20.0.5:443:tcp"},
		AutoAllowDefaultDNS: true,
		AutoDenyNodeLocal:   true,
	})
	if err != nil {
		t.Fatalf("golden hash error: %v", err)
	}
	const wantGolden = "a77ca2b12c81f411ac7d02536d5a1b8d9301db2e56cc71182b0b916f05b3c273"
	if goldenHash != wantGolden {
		t.Fatalf("golden hash = %q, want %q", goldenHash, wantGolden)
	}
}
