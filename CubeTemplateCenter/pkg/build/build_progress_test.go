// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
	"gorm.io/gorm"
)

// masterRecorder is a fake CubeMaster status endpoint that keeps every report.
type masterRecorder struct {
	mu      sync.Mutex
	reports []map[string]any
}

func (m *masterRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	m.reports = append(m.reports, body)
	m.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (m *masterRecorder) snapshot() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]any(nil), m.reports...)
}

// phases returns the phase of every RUNNING or FAILED report, in order,
// collapsing consecutive duplicates.
func (m *masterRecorder) phases() []string {
	var out []string
	for _, r := range m.snapshot() {
		status, _ := r["status"].(string)
		if status != templatecenter.JobStatusRunning && status != templatecenter.JobStatusFailed {
			continue
		}
		p, _ := r["phase"].(string)
		entry := status + ":" + p
		if len(out) == 0 || out[len(out)-1] != entry {
			out = append(out, entry)
		}
	}
	return out
}

func (m *masterRecorder) failed() (map[string]any, bool) {
	for _, r := range m.snapshot() {
		if r["status"] == templatecenter.JobStatusFailed {
			return r, true
		}
	}
	return nil, false
}

// stubProgressPreamble stubs preflight and PrepareSource (native mode, keeping
// the caller's progress callback) and points the reporter at a recorder.
func stubProgressPreamble(t *testing.T) *masterRecorder {
	t.Helper()
	savedPreflight := ensureBuildPreflight
	savedPrepare := prepareBuildSource
	ensureBuildPreflight = func(context.Context) error { return nil }
	prepareBuildSource = func(_ context.Context, spec image.SourceSpec) (*image.PreparedSource, error) {
		return &image.PreparedSource{Digest: lockTestDigest, ExportMode: image.ExportModeNative, OnPullProgress: spec.OnPullProgress}, nil
	}
	t.Cleanup(func() {
		ensureBuildPreflight = savedPreflight
		prepareBuildSource = savedPrepare
	})

	// The live pull snapshot goes to Redis, which unit tests do not have.
	savedCache := cachePullProgress
	savedUpdate := updatePullProgressCache
	savedDelete := deletePullProgressCache
	noRedis := func(context.Context, *basetypes.TemplateImageJobPullProgressMap) error { return nil }
	cachePullProgress = noRedis
	updatePullProgressCache = noRedis
	deletePullProgressCache = func(context.Context, string) error { return nil }
	t.Cleanup(func() {
		cachePullProgress = savedCache
		updatePullProgressCache = savedUpdate
		deletePullProgressCache = savedDelete
	})

	rec := &masterRecorder{}
	master := httptest.NewServer(rec)
	t.Cleanup(master.Close)
	t.Setenv(tcconfig.EnvMasterEndpoint, master.URL)
	t.Setenv("CUBE_ARTIFACT_STORE_BACKEND", "s3")
	t.Setenv("CUBEMASTER_ROOTFS_ARTIFACT_STORE_DIR", t.TempDir())

	savedGetDB := getDB
	getDB = func() *gorm.DB { return nil }
	t.Cleanup(func() { getDB = savedGetDB })

	base, max := reportBaseBackoff, reportMaxBackoff
	reportBaseBackoff, reportMaxBackoff = time.Millisecond, time.Millisecond
	t.Cleanup(func() { reportBaseBackoff, reportMaxBackoff = base, max })
	return rec
}

func shrinkLockWait(t *testing.T) {
	t.Helper()
	poll, beat := buildLockPollInterval, lockWaitHeartbeatInterval
	buildLockPollInterval, lockWaitHeartbeatInterval = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { buildLockPollInterval, lockWaitHeartbeatInterval = poll, beat })
}

func TestBuildReportsPhasesWhereTheWorkHappens(t *testing.T) {
	rec := stubProgressPreamble(t)
	savedBuildExt4 := buildExt4Artifact
	t.Cleanup(func() { buildExt4Artifact = savedBuildExt4 })
	buildExt4Artifact = func(ctx context.Context, source *image.PreparedSource, opts image.BuildOptions) (image.BuildResult, error) {
		// Native mode downloads and unpacks inside BuildExt4.
		source.OnPullProgress(image.PullProgress{TotalLayers: 2, CompletedLayers: 1})
		source.OnPullProgress(image.PullProgress{TotalLayers: 2, CompletedLayers: 2})
		if err := opts.PostRootfsExport(ctx, t.TempDir()); err != nil {
			return image.BuildResult{}, err
		}
		return image.BuildResult{}, errors.New("mkfs.ext4 failed")
	}

	err := Build(context.Background(), "job-phases", buildLockTestRequest("tpl-phases"), "", "", nil)
	if err == nil {
		t.Fatal("Build() = nil, want the injected mkfs failure")
	}
	want := []string{"RUNNING:PULLING", "RUNNING:UNPACKING", "RUNNING:BUILDING_EXT4", "FAILED:BUILDING_EXT4"}
	if got := rec.phases(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("phase sequence = %v, want %v", got, want)
	}
}

func TestBuildAttributesDownloadFailureToPulling(t *testing.T) {
	rec := stubProgressPreamble(t)
	savedBuildExt4 := buildExt4Artifact
	t.Cleanup(func() { buildExt4Artifact = savedBuildExt4 })
	buildExt4Artifact = func(_ context.Context, source *image.PreparedSource, _ image.BuildOptions) (image.BuildResult, error) {
		source.OnPullProgress(image.PullProgress{TotalLayers: 3, CompletedLayers: 1})
		return image.BuildResult{}, errors.New("failed to download layer 1: no data received for 2m0s")
	}

	if err := Build(context.Background(), "job-pull-fail", buildLockTestRequest("tpl-pull-fail"), "", "", nil); err == nil {
		t.Fatal("Build() = nil, want the injected download failure")
	}
	failed, ok := rec.failed()
	if !ok {
		t.Fatal("no FAILED report was sent")
	}
	if failed["phase"] != templatecenter.JobPhasePulling {
		t.Fatalf("FAILED phase = %v, want %s: the build never got past the download", failed["phase"], templatecenter.JobPhasePulling)
	}
	if got := rec.phases(); strings.Join(got, ",") != "RUNNING:PULLING,FAILED:PULLING" {
		t.Fatalf("phase sequence = %v, want only PULLING", got)
	}
}

func TestBuildWaiterHeartbeatsAndStopsWhenJobEnds(t *testing.T) {
	rec := stubProgressPreamble(t)
	shrinkLockWait(t)

	req := buildLockTestRequest("tpl-waiter")
	fingerprint := templatecenter.BuildTemplateSpecFingerprintWithEnvdSHA(req, lockTestDigest, "", "")
	unlock := artifactBuildLocks.Lock(fingerprint)
	defer unlock()

	var checks int32
	savedActive := checkBuildJobActive
	t.Cleanup(func() { checkBuildJobActive = savedActive })
	checkBuildJobActive = func(context.Context, string) (bool, string, error) {
		if atomic.AddInt32(&checks, 1) < 3 {
			return true, templatecenter.JobStatusRunning, nil
		}
		return false, templatecenter.JobStatusFailed, nil
	}

	done := make(chan error, 1)
	go func() { done <- Build(context.Background(), "job-waiter", req, "", "", nil) }()

	select {
	case err := <-done:
		if !errors.Is(err, errBuildJobNotActive) {
			t.Fatalf("Build() = %v, want errBuildJobNotActive", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not stop after its job ended")
	}

	heartbeats := 0
	for _, r := range rec.snapshot() {
		if r["status"] == templatecenter.JobStatusRunning && r["phase"] == templatecenter.JobPhasePulling {
			heartbeats++
		}
	}
	// One PULLING report at start plus one heartbeat per active check.
	if heartbeats < 3 {
		t.Fatalf("saw %d RUNNING/PULLING reports, want the initial one plus heartbeats while waiting", heartbeats)
	}
	if _, ok := rec.failed(); ok {
		t.Fatal("a waiter whose job already ended must not report FAILED over it")
	}
}

func TestBuildDockerAndDockerlessDoNotPrematurelyUnpack(t *testing.T) {
	t.Run("docker", func(t *testing.T) {
		rec := stubProgressPreamble(t)
		savedPrepare := prepareBuildSource
		savedBuildExt4 := buildExt4Artifact
		t.Cleanup(func() {
			prepareBuildSource = savedPrepare
			buildExt4Artifact = savedBuildExt4
		})
		prepareBuildSource = func(_ context.Context, spec image.SourceSpec) (*image.PreparedSource, error) {
			// Docker parser discovers layers lazily: layer 1 "Already exists"
			// yields TotalLayers=1, CompletedLayers=1 mid-pull.
			spec.OnPullProgress(image.PullProgress{TotalLayers: 1, CompletedLayers: 1})
			return nil, errors.New("docker pull failed on layer 2")
		}
		if err := Build(context.Background(), "job-docker-fail", buildLockTestRequest("tpl-docker-fail"), "", "", nil); err == nil {
			t.Fatal("Build() = nil, want docker pull failure")
		}
		if got := rec.phases(); strings.Join(got, ",") != "RUNNING:PULLING,FAILED:PULLING" {
			t.Fatalf("docker phase sequence = %v, want only PULLING", got)
		}
	})

	t.Run("dockerless", func(t *testing.T) {
		rec := stubProgressPreamble(t)
		savedPrepare := prepareBuildSource
		savedBuildExt4 := buildExt4Artifact
		t.Cleanup(func() {
			prepareBuildSource = savedPrepare
			buildExt4Artifact = savedBuildExt4
		})
		prepareBuildSource = func(_ context.Context, spec image.SourceSpec) (*image.PreparedSource, error) {
			return &image.PreparedSource{Digest: lockTestDigest, ExportMode: image.ExportModeDockerless, OnPullProgress: spec.OnPullProgress}, nil
		}
		buildExt4Artifact = func(ctx context.Context, source *image.PreparedSource, opts image.BuildOptions) (image.BuildResult, error) {
			// skopeo parser reports TotalLayers=len(seen), so blob 1 done has 1/1
			// while blob 2 is still downloading.
			source.OnPullProgress(image.PullProgress{TotalLayers: 1, CompletedLayers: 1})
			if got := rec.phases(); strings.Join(got, ",") != "RUNNING:PULLING" {
				t.Errorf("dockerless flipped phase prematurely after blob 1: %v", got)
			}
			if source.OnPullComplete != nil {
				source.OnPullComplete()
			}
			if err := opts.PostRootfsExport(ctx, t.TempDir()); err != nil {
				return image.BuildResult{}, err
			}
			return image.BuildResult{}, errors.New("mkfs.ext4 failed")
		}
		if err := Build(context.Background(), "job-dockerless", buildLockTestRequest("tpl-dockerless"), "", "", nil); err == nil {
			t.Fatal("Build() = nil, want injected mkfs failure")
		}
		want := []string{"RUNNING:PULLING", "RUNNING:UNPACKING", "RUNNING:BUILDING_EXT4", "FAILED:BUILDING_EXT4"}
		if got := rec.phases(); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("dockerless phase sequence = %v, want %v", got, want)
		}
	})
}

func TestBuildWaiterReportsFailedWhenCanceled(t *testing.T) {
	rec := stubProgressPreamble(t)
	shrinkLockWait(t)

	req := buildLockTestRequest("tpl-waiter-cancel")
	fingerprint := templatecenter.BuildTemplateSpecFingerprintWithEnvdSHA(req, lockTestDigest, "", "")
	unlock := artifactBuildLocks.Lock(fingerprint)
	defer unlock()

	waiting := make(chan struct{}, 1)
	savedActive := checkBuildJobActive
	t.Cleanup(func() { checkBuildJobActive = savedActive })
	checkBuildJobActive = func(context.Context, string) (bool, string, error) {
		select {
		case waiting <- struct{}{}:
		default:
		}
		return true, templatecenter.JobStatusRunning, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Build(ctx, "job-waiter-cancel", req, "", "", nil) }()

	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never entered the lock-wait loop")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Build() = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled waiter is still blocked on the in-process build lock")
	}
	failed, ok := rec.failed()
	if !ok {
		t.Fatal("a canceled waiter must report FAILED so the job does not stay RUNNING")
	}
	if msg, _ := failed["error_message"].(string); !strings.Contains(msg, "aborted") {
		t.Fatalf("FAILED error_message = %q, want it to say the build was aborted", msg)
	}
}

func TestKeyedMutexLockContext(t *testing.T) {
	k := newKeyedMutex()
	unlock := k.Lock("fp")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := k.LockContext(ctx, "fp", 0, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockContext on a held key = %v, want DeadlineExceeded", err)
	}

	stop := errors.New("stop")
	if _, err := k.LockContext(context.Background(), "fp", time.Millisecond, func() error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("LockContext = %v, want the onWait error", err)
	}

	acquired := make(chan func(), 1)
	go func() {
		u, err := k.LockContext(context.Background(), "fp", time.Millisecond, func() error { return nil })
		if err == nil {
			acquired <- u
		}
	}()
	select {
	case <-acquired:
		t.Fatal("second holder acquired the key while it was still held")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case u := <-acquired:
		u()
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire the key after it was released")
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.items) != 0 {
		t.Fatalf("keyedMutex leaked %d item(s) after every holder and waiter left", len(k.items))
	}
}
