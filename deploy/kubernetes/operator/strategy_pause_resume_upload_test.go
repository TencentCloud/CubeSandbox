package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEvaluateUploads(t *testing.T) {
	for _, tc := range []struct {
		name, policy, backend, pause, remote string
		stopping                             []string
		paused, pending, blocked             bool
		status                               int
	}{
		{name: "local compute", policy: "local", backend: "jfs", remote: "inprogress", paused: true},
		{name: "local storage includes user pause", policy: "local", backend: "JuiceFS", remote: "inprogress", stopping: []string{"jfs"}, pending: true},
		{name: "cubestor waits for cubestor", policy: "local", backend: "cubestor", remote: "inprogress", stopping: []string{"cubestor"}, pending: true},
		{name: "local storage blocks user pause with unknown upload status", policy: "local", backend: "jfs", pause: "READY", remote: "unknown", status: sandboxPaused, stopping: []string{"jfs"}, blocked: true},
		{name: "local compute ignores user pause with unknown upload status", policy: "local", backend: "jfs", pause: "READY", remote: "unknown", status: sandboxPaused},
		{name: "unaffected storage", policy: "local", backend: "cubestor", remote: "inprogress", stopping: []string{"jfs"}},
		{name: "upload includes other storage", policy: "upload", backend: "cubestor", remote: "running", stopping: []string{"jfs"}, pending: true},
		{name: "upload with legacy missing backend", policy: "upload", remote: "pending", pending: true},
		{name: "xfs is local", policy: "upload", backend: "reflink", status: sandboxPaused, paused: true},
		{name: "ready", policy: "upload", backend: "jfs", pause: "READY", remote: "ready", paused: true},
		{name: "pause failed before upload", policy: "upload", backend: "jfs", pause: "FAILED", remote: "pending", paused: true, blocked: true},
		{name: "old pause failure", policy: "upload", backend: "jfs", pause: "FAILED", remote: "pending"},
		{name: "old deletion failure", policy: "upload", backend: "jfs", pause: "DELETE_FAILED", remote: "pending"},
		{name: "upload failed", policy: "upload", backend: "jfs", remote: "failed", paused: true, blocked: true},
		{name: "old upload failed", policy: "upload", backend: "jfs", remote: "failed"},
		{name: "missing upload status", policy: "upload", backend: "jfs", status: sandboxPaused, paused: true, blocked: true},
		{name: "naturally exited", policy: "upload", backend: "jfs", status: 2, paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paused []string
			if tc.paused {
				paused = []string{"sandbox"}
			}
			pending, err := evaluateUploads([]upgradeSandbox{{ID: "sandbox", Backend: tc.backend, PauseStatus: tc.pause, RemoteStatus: tc.remote, Status: tc.status}}, paused, tc.policy, tc.stopping)
			if slices.Contains(pending, "sandbox") != tc.pending || (err != nil) != tc.blocked {
				t.Fatalf("evaluateUploads: pending=%v, error=%v; want pending=%v, blocked=%v", pending, err, tc.pending, tc.blocked)
			}
		})
	}
}

func TestEvaluateUploadsStopsEveryListedBackend(t *testing.T) {
	pending, err := evaluateUploads([]upgradeSandbox{
		{ID: "juice", Backend: "JuiceFS", RemoteStatus: "inprogress"},
		{ID: "cube", Backend: "cubestor", RemoteStatus: "pending"},
		{ID: "local", Backend: "xfs", RemoteStatus: "inprogress"},
		{ID: "other", Backend: "nfs", RemoteStatus: "running"},
	}, nil, uploadPolicyLocal, []string{"jfs", "cubestor"})
	if err != nil || !slices.Equal(pending, []string{"cube", "juice"}) {
		t.Fatalf("pending=%v err=%v", pending, err)
	}
}

func TestUploadBudgetAndPolicyChanges(t *testing.T) {
	api := &pauseTestAPI{healthy: true, ip: "pod-address", sandboxes: map[string]int{"uploading": sandboxPaused},
		snapshots: map[string]upgradeSandbox{"uploading": {Backend: "jfs", RemoteStatus: "inprogress"}}}
	newStrategy, node, set, advance := pauseFixture(t, api)
	ctx := context.Background()
	strategy := newStrategy()
	strategy.config.UploadPolicy = uploadPolicyUpload
	strategy.config.DrainTimeoutSeconds = 10
	strategy.config.UploadTimeoutSeconds = 15
	check := func(stopping []string, wantReady bool, wantPhase string, wantErr string) {
		t.Helper()
		ready, phase, err := strategy.Prepare(ctx, node, set, stopping)
		if ready != wantReady || phase != wantPhase || (err != nil) != (wantErr != "") || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Fatalf("Prepare = %v, %q, %v; want %v, %q, %q", ready, phase, err, wantReady, wantPhase, wantErr)
		}
	}
	check(nil, false, "isolating", "")
	advance(9 * time.Second)
	check(nil, false, "uploading", "")
	advance(2 * time.Second)
	check(nil, false, "uploading", "")
	advance(14 * time.Second)
	check(nil, false, "uploading", "within 15s (uploading: [uploading])")
	state, err := strategy.loadState(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	state.paused = []string{"uploading"}
	if err := strategy.saveState(ctx, state, false); err != nil {
		t.Fatal(err)
	}
	setRemoteStatus := func(status string) {
		api.mu.Lock()
		defer api.mu.Unlock()
		api.snapshots["uploading"] = upgradeSandbox{Backend: "jfs", RemoteStatus: status}
	}
	setRemoteStatus("failed")
	check(nil, false, "uploading", "pause snapshot upload failed")
	setRemoteStatus("ready")
	check(nil, false, "uploading", "increase uploadTimeoutSeconds or roll back")
	setRemoteStatus("inprogress")
	strategy.config.UploadTimeoutSeconds = 30
	check(nil, false, "uploading", "")
	strategy.config.UploadPolicy = uploadPolicyLocal
	check([]string{"jfs"}, false, "uploading", "")
	api.mu.Lock()
	api.inventError = true
	api.mu.Unlock()
	check(nil, false, "pausing", "inventory unavailable")
	api.mu.Lock()
	api.inventError = false
	api.mu.Unlock()
	check(nil, true, "resuming", "")
	setRemoteStatus("ready")
	check([]string{"jfs"}, true, "resuming", "")
}

func TestUploadGateRechecksBeforeReplacement(t *testing.T) {
	api := &pauseTestAPI{sandboxes: map[string]int{}, lateSandbox: upgradeSandbox{
		ID: "late", Status: sandboxPaused, Backend: "jfs", RemoteStatus: "inprogress",
	}}
	newStrategy, node, set, advance := pauseFixture(t, api)
	strategy := newStrategy()
	ctx := context.Background()
	stopping := []string{"jfs"}
	if _, _, err := strategy.Prepare(ctx, node, set, stopping); err != nil {
		t.Fatal(err)
	}
	advance(schedulerSync)
	if ready, phase, err := strategy.Prepare(ctx, node, set, stopping); ready || phase != "uploading" || err != nil {
		t.Fatalf("a late upload must block replacement: ready=%v phase=%q err=%v", ready, phase, err)
	}
}
