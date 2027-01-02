// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/remotestatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
	"gorm.io/gorm"
)

func TestBuildSnapshotRequestsUsesSnapshotID(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
		Annotations: map[string]string{
			constants.CubeAnnotationsSystemDiskSize: "20",
			sandbox.AnnotationPluginVolumeSources:   `[{"name":"data","driver":"s3","private_data":"secret"}]`,
		},
	}

	createReq, storedReq, err := buildSnapshotRequests(req, "snap-123", "snap-name")
	if err != nil {
		t.Fatalf("buildSnapshotRequests returned error: %v", err)
	}
	for _, item := range []*sandboxtypes.CreateCubeSandboxReq{createReq, storedReq} {
		if got := item.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]; got != "snap-123" {
			t.Fatalf("snapshot annotation = %q, want snap-123", got)
		}
		if got := constants.GetAppSnapshotVersion(item.Annotations); got != DefaultTemplateVersion {
			t.Fatalf("snapshot version = %q, want %q", got, DefaultTemplateVersion)
		}
	}
	if _, ok := storedReq.Annotations[sandbox.AnnotationPluginVolumeSources]; ok {
		t.Fatal("stored snapshot request must not retain runtime plugin volume source metadata")
	}
	if _, ok := createReq.Annotations[sandbox.AnnotationPluginVolumeSources]; !ok {
		t.Fatal("live create request should remain unchanged")
	}
}

func TestSubmitSandboxSnapshotRejectsReservedPrefixName(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		t.Fatal("create request must not be loaded for an invalid snapshot name")
		return nil, nil
	}

	_, err := SubmitSandboxSnapshot(context.Background(), "req-1", "sb-1", "node-1", "10.0.0.1", "snap-backup", "", snapshotmode.Full)
	if !errors.Is(err, ErrInvalidSnapshotName) {
		t.Fatalf("err = %v, want ErrInvalidSnapshotName", err)
	}
}

func TestSubmitSandboxSnapshotFreezesOriginMachineType(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&models.SnapshotRecord{},
		&models.TemplateImageJob{},
		&models.TemplateReplica{},
		&models.SnapshotRuntimeActive{},
	))
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	resetSnapshotStorageCachesForTest(t)
	cacheSnapshotStorageState("node-mt", "10.0.0.1", snapshotStorageState{
		NodeID: "node-mt", NodeIP: "10.0.0.1", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	cacheSnapshotStorageState("node-blank", "10.0.0.2", snapshotStorageState{
		NodeID: "node-blank", NodeIP: "10.0.0.2", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	localcache.SetNodeForTest(&node.Node{
		InsID:      "node-mt",
		IP:         "10.0.0.1",
		NodeLabels: map[string]string{constants.LabelMachineType: "intel-k66"},
	})
	localcache.SetNodeForTest(&node.Node{InsID: "node-blank", IP: "10.0.0.2"})

	origLoad := loadSandboxCreateRequestFn
	t.Cleanup(func() { loadSandboxCreateRequestFn = origLoad })
	loadSandboxCreateRequestFn = func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox", Annotations: map[string]string{}}, nil
	}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(executeSnapshotCreateJob, func(_ context.Context, info *sandboxtypes.TemplateImageJobInfo, _ *sandboxtypes.CreateCubeSandboxReq, _, _, _, _ string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return info, nil
	})

	ctx := context.Background()
	for _, tc := range []struct {
		sandboxID, nodeID, nodeIP, want string
	}{
		{"sb-mt", "node-mt", "10.0.0.1", "intel-k66"},
		{"sb-blank", "node-blank", "10.0.0.2", ""},
	} {
		t.Run(tc.sandboxID, func(t *testing.T) {
			info, err := SubmitSandboxSnapshot(ctx, "req-"+tc.sandboxID, tc.sandboxID, tc.nodeID, tc.nodeIP, "snap", "", snapshotmode.Full)
			if err != nil {
				t.Fatalf("SubmitSandboxSnapshot: %v", err)
			}
			got, err := GetSnapshotInfo(ctx, info.TemplateID, false)
			if err != nil {
				t.Fatalf("GetSnapshotInfo: %v", err)
			}
			if got.OriginMachineType != tc.want {
				t.Fatalf("GetSnapshotInfo OriginMachineType = %q, want %q", got.OriginMachineType, tc.want)
			}
			src, err := GetSnapshotRestoreSource(ctx, info.TemplateID)
			if err != nil {
				t.Fatalf("GetSnapshotRestoreSource: %v", err)
			}
			if src.OriginMachineType != tc.want {
				t.Fatalf("GetSnapshotRestoreSource OriginMachineType = %q, want %q", src.OriginMachineType, tc.want)
			}
		})
	}
}

func TestBuildSnapshotRequestsStampsSnapshotNameAsAlias(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateAlias: "python-runtime",
		},
		Labels: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateAlias: "python-runtime",
		},
	}

	createReq, storedReq, err := buildSnapshotRequests(req, "snap-456", "my-snap")
	if err != nil {
		t.Fatalf("buildSnapshotRequests returned error: %v", err)
	}
	for _, item := range []*sandboxtypes.CreateCubeSandboxReq{createReq, storedReq} {
		if got := item.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]; got != "my-snap" {
			t.Fatalf("snapshot request alias = %q, want my-snap (replacing the source template's)", got)
		}
		if _, ok := item.Labels[constants.CubeAnnotationAppSnapshotTemplateAlias]; ok {
			t.Fatal("inherited source template alias must be scrubbed from labels")
		}
	}
}

func TestBuildSnapshotRequestsUnnamedSnapshotHasNoAlias(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateAlias: "python-runtime",
		},
	}

	_, storedReq, err := buildSnapshotRequests(req, "snap-789", "")
	if err != nil {
		t.Fatalf("buildSnapshotRequests returned error: %v", err)
	}
	if _, ok := storedReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]; ok {
		t.Fatal("unnamed snapshot must carry no alias")
	}
}

func TestSubmitSandboxSnapshotReusesExistingRequest(t *testing.T) {
	publisher, err := webhook.NewBufferedPublisher(2)
	if err != nil {
		t.Fatal(err)
	}
	SetWebhookPublisher(publisher)
	defer func() {
		SetWebhookPublisher(nil)
		if len(publisher.Events()) != 0 {
			t.Fatal("reused request must not emit another checkpoint")
		}
	}()
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Annotations:  map[string]string{},
		}, nil
	}
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{
			JobID:       "job-existing",
			Operation:   JobOperationSnapshotCreate,
			RequestJSON: `{"request_id":"req-existing","sandbox_id":"sb-1","node_id":"node-1","node_ip":"10.0.0.1","display_name":"snap"}`,
		}, nil
	})
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return &sandboxtypes.TemplateImageJobInfo{
			JobID:      jobID,
			TemplateID: "snap-existing",
			Status:     JobStatusReady,
		}, nil
	})
	patches.ApplyFunc(snapshotCreateRequestMatches, func(_, _, _, _, _, _, _ string, _ snapshotmode.Mode, _ int64, _ *sandboxtypes.CreateCubeSandboxReq) bool {
		return true
	})

	info, err := SubmitSandboxSnapshot(context.Background(), "req-existing", "sb-1", "node-1", "10.0.0.1", "snap", "", snapshotmode.Full)
	if err != nil {
		t.Fatalf("SubmitSandboxSnapshot returned error: %v", err)
	}
	if info == nil || info.JobID != "job-existing" {
		t.Fatalf("unexpected job info: %#v", info)
	}
}

func TestSubmitSandboxSnapshotRetryMatchesExistingSnapshotID(t *testing.T) {
	publisher, err := webhook.NewBufferedPublisher(2)
	if err != nil {
		t.Fatal(err)
	}
	SetWebhookPublisher(publisher)
	defer func() {
		SetWebhookPublisher(nil)
		if len(publisher.Events()) != 0 {
			t.Fatal("reused request must not emit another checkpoint")
		}
	}()
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	_, storedReq, err := buildSnapshotRequests(&sandboxtypes.CreateCubeSandboxReq{
		Request:      &sandboxtypes.Request{RequestID: "req-existing"},
		InstanceType: "cubebox",
		Annotations:  map[string]string{},
	}, "snap-existing", "snap")
	if err != nil {
		t.Fatalf("buildSnapshotRequests returned error: %v", err)
	}
	storedReq.Annotations[constants.CubeAnnotationStorageBackend] = constants.SnapshotBackendXFS
	storedReq.Backend = constants.SnapshotBackendXFS
	requestJSON, err := marshalSnapshotCreateRequest(snapshotCreateJobRequest{
		RequestID:       "req-existing",
		SandboxID:       "sb-1",
		SnapshotID:      "snap-existing",
		NodeID:          "node-1",
		NodeIP:          "10.0.0.1",
		DisplayName:     "snap",
		Backend:         constants.SnapshotBackendXFS,
		SpecFingerprint: buildCommitTemplateSpecFingerprint(storedReq),
	})
	if err != nil {
		t.Fatalf("marshalSnapshotCreateRequest returned error: %v", err)
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Annotations:  map[string]string{},
		}, nil
	}
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{
			TemplateID:  "snap-existing",
			JobID:       "job-existing",
			Operation:   JobOperationSnapshotCreate,
			RequestJSON: requestJSON,
		}, nil
	})
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return &sandboxtypes.TemplateImageJobInfo{
			JobID:      jobID,
			TemplateID: "snap-existing",
			Status:     JobStatusReady,
		}, nil
	})

	info, err := SubmitSandboxSnapshot(context.Background(), "req-existing", "sb-1", "node-1", "10.0.0.1", "snap", "", snapshotmode.Full)
	if err != nil {
		t.Fatalf("SubmitSandboxSnapshot returned error: %v", err)
	}
	if info == nil || info.JobID != "job-existing" {
		t.Fatalf("unexpected job info: %#v", info)
	}
}

func TestSubmitSandboxSnapshotResumesPendingExistingRequest(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	ran := false
	infoCalls := 0

	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Annotations:  map[string]string{},
		}, nil
	}
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{
			JobID:     "job-pending",
			Operation: JobOperationSnapshotCreate,
		}, nil
	})
	patches.ApplyFunc(snapshotCreateRequestMatches, func(_, _, _, _, _, _, _ string, _ snapshotmode.Mode, _ int64, _ *sandboxtypes.CreateCubeSandboxReq) bool {
		return true
	})
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		infoCalls++
		status := JobStatusPending
		if infoCalls > 1 {
			status = JobStatusReady
		}
		return &sandboxtypes.TemplateImageJobInfo{
			JobID:      jobID,
			RequestID:  "req-pending",
			TemplateID: "snap-existing",
			Status:     status,
		}, nil
	})
	patches.ApplyFunc(claimSnapshotJobExecution, func(ctx context.Context, jobID, phase string, progress int32) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(runSnapshotCreateJob, func(ctx context.Context, jobID, sandboxID, nodeID, nodeIP string, createReq, storedReq *sandboxtypes.CreateCubeSandboxReq) error {
		ran = true
		return nil
	})

	info, err := SubmitSandboxSnapshot(context.Background(), "req-pending", "sb-1", "node-1", "10.0.0.1", "snap", "", snapshotmode.Full)
	if err != nil {
		t.Fatalf("expected pending existing request to resume, got %v", err)
	}
	if !ran {
		t.Fatal("expected pending existing request to execute snapshot job")
	}
	if info == nil || info.Status != JobStatusReady {
		t.Fatalf("unexpected job info: %#v", info)
	}
}

func TestSubmitSandboxSnapshotReturnsStoredFailureForExistingRequest(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Annotations:  map[string]string{},
		}, nil
	}
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{
			JobID:     "job-failed",
			Operation: JobOperationSnapshotCreate,
		}, nil
	})
	patches.ApplyFunc(snapshotCreateRequestMatches, func(_, _, _, _, _, _, _ string, _ snapshotmode.Mode, _ int64, _ *sandboxtypes.CreateCubeSandboxReq) bool {
		return true
	})
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return &sandboxtypes.TemplateImageJobInfo{
			JobID:        jobID,
			RequestID:    "req-failed",
			TemplateID:   "snap-existing",
			Status:       JobStatusFailed,
			ErrorMessage: "snapshot create failed",
		}, nil
	})

	_, err := SubmitSandboxSnapshot(context.Background(), "req-failed", "sb-1", "node-1", "10.0.0.1", "snap", "", snapshotmode.Full)
	if err == nil {
		t.Fatal("expected stored failure for existing request")
	}
	if err.Error() != "snapshot create failed" {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestFinalizeSynchronousSnapshotJobEnforcesTerminalContract pins down the
// gate that makes CubeMaster's snapshot create / rollback / *delete*
// synchronous: the finalizer accepts only `READY` (success) or `FAILED`
// (typed error), and converts every non-terminal status into a synthetic
// error.  This is the load-bearing invariant that lets CubeAPI / external
// SDKs treat `DeleteSnapshot` as a synchronous RPC — see
// SDKs treat `DeleteSnapshot` as a synchronous RPC — CubeAPI waits for
// a terminal state and does not expose a polling interface.  If a future refactor
// would start observing "the API said success but the snapshot is still
// being deleted" races; this test fails first.
func TestFinalizeSynchronousSnapshotJobEnforcesTerminalContract(t *testing.T) {
	cases := []struct {
		name        string
		info        *sandboxtypes.TemplateImageJobInfo
		wantNilInfo bool
		wantErr     bool
		errContains string
	}{
		{
			name:    "nil info is rejected",
			info:    nil,
			wantErr: true,
		},
		{
			name:        "ready returns the info verbatim",
			info:        &sandboxtypes.TemplateImageJobInfo{JobID: "job-ready", Status: JobStatusReady},
			wantNilInfo: false,
			wantErr:     false,
		},
		{
			name:        "lower-case ready is normalised",
			info:        &sandboxtypes.TemplateImageJobInfo{JobID: "job-ready-lc", Status: strings.ToLower(JobStatusReady)},
			wantNilInfo: false,
			wantErr:     false,
		},
		{
			name:        "failed is converted to a typed error",
			info:        &sandboxtypes.TemplateImageJobInfo{JobID: "job-failed", Status: JobStatusFailed, ErrorMessage: "cubelet rejected"},
			wantErr:     true,
			errContains: "cubelet rejected",
		},
		{
			name:        "pending leaks would break the synchronous contract",
			info:        &sandboxtypes.TemplateImageJobInfo{JobID: "job-pending", Status: JobStatusPending},
			wantErr:     true,
			errContains: "did not reach terminal status synchronously",
		},
		{
			name:        "running leaks would break the synchronous contract",
			info:        &sandboxtypes.TemplateImageJobInfo{JobID: "job-running", Status: JobStatusRunning},
			wantErr:     true,
			errContains: "did not reach terminal status synchronously",
		},
		{
			name:        "blank status is treated as non-terminal",
			info:        &sandboxtypes.TemplateImageJobInfo{JobID: "job-blank", Status: "  "},
			wantErr:     true,
			errContains: "did not reach terminal status synchronously",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := finalizeSynchronousSnapshotJob(tc.info)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error for %q, got info=%+v", tc.name, got)
				}
				if tc.errContains != "" && !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.name, err)
			}
			if tc.wantNilInfo {
				if got != nil {
					t.Fatalf("expected nil info, got %+v", got)
				}
				return
			}
			if got == nil || got.JobID != tc.info.JobID {
				t.Fatalf("expected info passthrough for %q, got %+v", tc.name, got)
			}
		})
	}
}

func TestSynchronousSnapshotJobContextDetachesFromParentCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()

	ctx, cancel := synchronousSnapshotJobContext(parent, "snapshot_create", map[string]any{"job_id": "job-1"})
	defer cancel()

	select {
	case <-ctx.Done():
		t.Fatalf("snapshot execution context should not inherit parent cancellation: %v", ctx.Err())
	default:
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("snapshot execution context should set a deadline")
	}
	remaining := time.Until(deadline)
	if remaining <= 0 || remaining > snapshotOperationTimeout {
		t.Fatalf("unexpected snapshot execution deadline remaining: %s", remaining)
	}
}

func TestParseSystemDiskSizeBytes(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationsSystemDiskSize: "20",
		},
	}
	if got := parseSystemDiskSizeBytes(req); got != 20<<30 {
		t.Fatalf("parseSystemDiskSizeBytes=%d, want %d", got, uint64(20<<30))
	}
}

func TestClassifySnapshotStorageMode(t *testing.T) {
	cases := []struct {
		name string
		used uint64
		want snapshotStorageMode
	}{
		{name: "healthy", used: 60, want: snapshotStorageModeHealthy},
		{name: "warn", used: 72, want: snapshotStorageModeWarn},
		{name: "reject", used: 86, want: snapshotStorageModeReject},
		{name: "delete-only", used: 95, want: snapshotStorageModeDeleteOnly},
	}
	for _, tc := range cases {
		if got := classifySnapshotStorageMode(tc.used); got != tc.want {
			t.Fatalf("%s: classifySnapshotStorageMode(%d)=%s, want %s", tc.name, tc.used, got, tc.want)
		}
	}
}

func TestDerivedUsagePct(t *testing.T) {
	cases := []struct {
		name    string
		metrics map[string]uint64
		want    uint64
	}{
		{name: "healthy", metrics: map[string]uint64{"total_bytes": 1000, "used_bytes": 250}, want: 25},
		{name: "full", metrics: map[string]uint64{"total_bytes": 1000, "used_bytes": 1000}, want: 100},
		{name: "over-reported caps at 100", metrics: map[string]uint64{"total_bytes": 1000, "used_bytes": 1500}, want: 100},
		{name: "missing total", metrics: map[string]uint64{"used_bytes": 50}, want: 0},
		{name: "zero total", metrics: map[string]uint64{"total_bytes": 0, "used_bytes": 50}, want: 0},
	}
	for _, tc := range cases {
		if got := derivedUsagePct(tc.metrics); got != tc.want {
			t.Fatalf("%s: derivedUsagePct=%d, want %d", tc.name, got, tc.want)
		}
	}
}

// After Phase 3 master only requires node identity on the replica row; the
// physical references (rootfs/memory vol, meta_dir) live in cubelet's local
// snapshot catalog. The validator therefore only rejects rows without a way
// to address the node.
func TestValidateSnapshotReadyReplicaRequiresNodeIdentity(t *testing.T) {
	if err := validateSnapshotReadyReplica(ReplicaStatus{}); err == nil {
		t.Fatal("expected validateSnapshotReadyReplica to reject empty replica")
	}
	if err := validateSnapshotReadyReplica(ReplicaStatus{NodeID: "node-a"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := validateSnapshotReadyReplica(ReplicaStatus{NodeIP: "10.0.0.1"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// After Phase 3 the snapshot replica row is intentionally thin: only the
// node identity and lifecycle bookkeeping survive. Physical references such
// as rootfs_vol / memory_vol / meta_dir / snapshot_path are no longer
// persisted on master; cubelet's local catalog is the source of truth and is
// queried lazily at rollback/cleanup/reconcile time. This test pins that
// contract so an accidental regression that re-adds physical writes here is
// caught immediately.
func TestRunSnapshotCreateJobWritesThinReplica(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var upserted ReplicaStatus
	var upsertCalled bool
	var readyTemplate bool
	var readyJob bool

	patches.ApplyFunc(cubelet.CommitSandbox, func(ctx context.Context, calleeEp string, req *cubeboxv1.CommitSandboxRequest) (*cubeboxv1.CommitSandboxResponse, error) {
		return &cubeboxv1.CommitSandboxResponse{
			Ret:          &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
			SnapshotPath: "/data/snapshots/snap-1",
			RootfsVol:    "tpl-snap-1-rootfs",
			MemoryVol:    "tpl-snap-1-memory",
			RootfsKind:   "snapshot",
			MemoryKind:   "volume",
		}, nil
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string {
		return hostIP
	})
	patchSnapshotCompletionForTest(patches)
	patches.ApplyFunc(UpsertReplica, func(ctx context.Context, templateID, instanceType string, replica ReplicaStatus) error {
		upsertCalled = true
		upserted = replica
		return nil
	})
	patches.ApplyFunc(updateSnapshotFields, func(ctx context.Context, templateID string, fields map[string]any) error {
		if _, ok := fields["export_uuids"]; ok {
			t.Fatal("xfs snapshot must not persist export_uuids")
		}
		if _, ok := fields["remote_status"]; ok {
			t.Fatal("xfs snapshot must not persist remote_status")
		}
		if status, ok := fields["status"].(string); ok && status == StatusReady {
			readyTemplate = true
		}
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error {
		if status, ok := fields["status"].(string); ok && status == JobStatusReady {
			readyJob = true
		}
		return nil
	})
	patches.ApplyFunc(setTemplateLocalityCache, func(templateID string, replicas []ReplicaStatus) {})
	patches.ApplyFunc(setTemplateRequestCache, func(templateID string, req *sandboxtypes.CreateCubeSandboxReq) error { return nil })
	// localcache.RegisterTemplateReplica is a one-line wrapper that gomonkey
	// cannot patch reliably (it may inline). Skip its real implementation by
	// short-circuiting via package init: defer-restored later.
	patches.ApplyFunc(registerTemplateReplicaForSnapshot, func(templateID, nodeID string, sizeBytes int64) {})
	// The job reads the snapshot record for its artifact mode; the record is
	// written in the same transaction as the job.
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Backend: constants.SnapshotBackendXFS}, nil
	})
	patches.ApplyFunc(getTemplateImageJobRecordByID, func(ctx context.Context, jobID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})

	if err := runSnapshotCreateJob(context.Background(), "job-1", "sb-1", "node-a", "10.0.0.1", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: "snap-1",
		},
		SnapshotDir: "/data/snapshots/snap-1",
	}, &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
	}); err != nil {
		t.Fatalf("runSnapshotCreateJob returned error: %v", err)
	}

	if !upsertCalled {
		t.Fatal("expected UpsertReplica to be called on commit success")
	}
	if !readyTemplate || !readyJob {
		t.Fatalf("expected template + job to reach READY (template=%t job=%t)", readyTemplate, readyJob)
	}
	// v5: ReplicaStatus no longer carries any physical fields, so accidental
	// regressions cannot even compile. Verify control-plane identity only.
	if upserted.NodeID != "node-a" || upserted.NodeIP != "10.0.0.1" {
		t.Fatalf("snapshot replica must carry node identity, got %+v", upserted)
	}
}

func TestRunSnapshotCreateJobPersistsSharedRemoteStatus(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var persisted map[string]any
	patches.ApplyFunc(cubelet.CommitSandbox, func(ctx context.Context, calleeEp string, req *cubeboxv1.CommitSandboxRequest) (*cubeboxv1.CommitSandboxResponse, error) {
		return &cubeboxv1.CommitSandboxResponse{
			Ret:         &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
			RemoteUuids: `{"rootfs":"r1","memory":"m1"}`,
		}, nil
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Backend: constants.SnapshotBackendJFS}, nil
	})
	patches.ApplyFunc(getTemplateImageJobRecordByID, func(ctx context.Context, jobID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patchSnapshotCompletionForTest(patches)
	patches.ApplyFunc(UpsertReplica, func(ctx context.Context, templateID, instanceType string, replica ReplicaStatus) error {
		return nil
	})
	patches.ApplyFunc(updateSnapshotFields, func(ctx context.Context, templateID string, fields map[string]any) error {
		persisted = fields
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error { return nil })
	patches.ApplyFunc(setTemplateLocalityCache, func(templateID string, replicas []ReplicaStatus) {})
	patches.ApplyFunc(setTemplateRequestCache, func(templateID string, req *sandboxtypes.CreateCubeSandboxReq) error { return nil })
	patches.ApplyFunc(registerTemplateReplicaForSnapshot, func(templateID, nodeID string, sizeBytes int64) {})

	if err := runSnapshotCreateJob(context.Background(), "job-1", "sb-1", "node-a", "10.0.0.1", &sandboxtypes.CreateCubeSandboxReq{
		Backend:      constants.SnapshotBackendJFS,
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: "snap-1",
		},
	}, &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
	}); err != nil {
		t.Fatalf("runSnapshotCreateJob returned error: %v", err)
	}
	if persisted == nil {
		t.Fatal("expected updateSnapshotFields")
	}
	if _, ok := persisted["export_uuids"]; ok {
		t.Fatalf("shared-backend snapshots must not write export_uuids, got %v", persisted["export_uuids"])
	}
	if persisted["remote_status"] != constants.RemoteStatusInProgress {
		t.Fatalf("remote_status=%v", persisted["remote_status"])
	}
}

func TestRunSnapshotCreateJobAnchorsTTLExpiryAtReady(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	const ttlSeconds = 3600
	requestJSON, err := marshalSnapshotCreateRequest(snapshotCreateJobRequest{
		RequestID:  "req-1",
		SandboxID:  "sb-1",
		SnapshotID: "snap-1",
		TTLSeconds: ttlSeconds,
	})
	if err != nil {
		t.Fatalf("marshalSnapshotCreateRequest: %v", err)
	}

	var persisted map[string]any
	patches.ApplyFunc(cubelet.CommitSandbox, func(ctx context.Context, calleeEp string, req *cubeboxv1.CommitSandboxRequest) (*cubeboxv1.CommitSandboxResponse, error) {
		return &cubeboxv1.CommitSandboxResponse{
			Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		}, nil
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		expired := time.Now().Add(-time.Hour)
		return &models.SnapshotRecord{SnapshotID: snapshotID, Backend: constants.SnapshotBackendXFS, ExpiresAt: &expired}, nil
	})
	patches.ApplyFunc(getTemplateImageJobRecordByID, func(ctx context.Context, jobID string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{JobID: jobID, RequestJSON: requestJSON}, nil
	})
	patchSnapshotCompletionForTest(patches)
	patches.ApplyFunc(UpsertReplica, func(ctx context.Context, templateID, instanceType string, replica ReplicaStatus) error {
		return nil
	})
	patches.ApplyFunc(updateSnapshotFields, func(ctx context.Context, templateID string, fields map[string]any) error {
		persisted = fields
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error { return nil })
	patches.ApplyFunc(setTemplateLocalityCache, func(templateID string, replicas []ReplicaStatus) {})
	patches.ApplyFunc(setTemplateRequestCache, func(templateID string, req *sandboxtypes.CreateCubeSandboxReq) error { return nil })
	patches.ApplyFunc(registerTemplateReplicaForSnapshot, func(templateID, nodeID string, sizeBytes int64) {})

	finalizeStart := time.Now()
	if err := runSnapshotCreateJob(context.Background(), "job-1", "sb-1", "node-a", "10.0.0.1", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: "snap-1",
		},
	}, &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
	}); err != nil {
		t.Fatalf("runSnapshotCreateJob returned error: %v", err)
	}
	finalizeEnd := time.Now()

	if persisted == nil {
		t.Fatal("expected updateSnapshotFields")
	}
	if persisted["status"] != StatusReady {
		t.Fatalf("status=%v, want READY", persisted["status"])
	}
	expiresAt, ok := persisted["expires_at"].(time.Time)
	if !ok {
		t.Fatalf("expires_at missing or not time.Time: %T %v", persisted["expires_at"], persisted["expires_at"])
	}
	wantEarliest := finalizeStart.Add(ttlSeconds * time.Second)
	wantLatest := finalizeEnd.Add(ttlSeconds * time.Second)
	if expiresAt.Before(wantEarliest) || expiresAt.After(wantLatest) {
		t.Fatalf("expires_at=%v, want within [%v, %v] (finalize time + TTL)", expiresAt, wantEarliest, wantLatest)
	}
}

// Cubelet must echo the mode it actually produced. A full artifact behind an
// fs-only request would make Master advertise a memory-free snapshot that has
// memory (or the reverse), so the job fails instead of recording it.
func TestRunSnapshotCreateJobRejectsMismatchedModeFromCubelet(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var persisted map[string]any
	patches.ApplyFunc(cubelet.CommitSandbox, func(ctx context.Context, calleeEp string, req *cubeboxv1.CommitSandboxRequest) (*cubeboxv1.CommitSandboxResponse, error) {
		return &cubeboxv1.CommitSandboxResponse{
			Ret:          &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
			SnapshotPath: "/data/snapshots/snap-1",
			SnapshotMode: string(snapshotmode.Full),
			RemoteUuids:  `{"rootfs":"r1","memory":"m1"}`,
		}, nil
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.CleanupTemplate, func(ctx context.Context, calleeEp string, req *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
		return &cubeboxv1.CleanupTemplateResponse{Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success}}, nil
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Backend: constants.SnapshotBackendJFS, Mode: string(snapshotmode.FsOnly)}, nil
	})
	patches.ApplyFunc(deleteReplicasByTemplateID, func(ctx context.Context, templateID string) error { return nil })
	patches.ApplyFunc(updateSnapshotFields, func(ctx context.Context, templateID string, fields map[string]any) error {
		persisted = fields
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error { return nil })
	patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {})

	if err := runSnapshotCreateJob(context.Background(), "job-1", "sb-1", "node-a", "10.0.0.1", &sandboxtypes.CreateCubeSandboxReq{
		Backend:      constants.SnapshotBackendJFS,
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: "snap-1",
		},
	}, &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
	}); err != nil {
		t.Fatalf("runSnapshotCreateJob returned error: %v", err)
	}
	if persisted == nil {
		t.Fatal("expected the snapshot to be marked failed")
	}
	if persisted["status"] != StatusFailed {
		t.Fatalf("status=%v, want failed", persisted["status"])
	}
	lastError, _ := persisted["last_error"].(string)
	if !strings.Contains(lastError, "produced snapshot mode") {
		t.Fatalf("last_error=%q, want the mode mismatch", lastError)
	}
}

func TestExecuteSnapshotCreateJobReturnsTerminalPersistenceError(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(claimSnapshotJobExecution, func(ctx context.Context, jobID, phase string, progress int32) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(runSnapshotCreateJob, func(ctx context.Context, jobID, sandboxID, nodeID, nodeIP string, createReq, storedReq *sandboxtypes.CreateCubeSandboxReq) error {
		return errors.New("persist ready status failed")
	})

	_, err := executeSnapshotCreateJob(context.Background(), &sandboxtypes.TemplateImageJobInfo{
		JobID:      "job-1",
		TemplateID: "snap-1",
		Status:     JobStatusPending,
	}, &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{RequestID: "req-1"},
	}, "sb-1", "node-a", "10.0.0.1", "snap-name")
	if err == nil {
		t.Fatal("expected executeSnapshotCreateJob to return persistence error")
	}
	if err.Error() != "persist ready status failed" {
		t.Fatalf("unexpected error: %v", err)
	}
}

// After Phase 3 master no longer enumerates cubecow object refs when issuing
// snapshot cleanup. Each replica becomes a node-addressed locator with empty
// Objects; cubelet derives the canonical names from snapshot_id locally.
func TestSnapshotDeleteLocatorsEmitsNodeAddressedLocators(t *testing.T) {
	locators, err := snapshotDeleteLocators(&templateCleanupTargets{
		Replicas: []models.TemplateReplica{{
			TemplateID: "snap-1",
			NodeID:     "node-a",
			NodeIP:     "10.0.0.1",
		}},
	})
	if err != nil {
		t.Fatalf("snapshotDeleteLocators returned error: %v", err)
	}
	if len(locators) != 1 {
		t.Fatalf("unexpected locators: %+v", locators)
	}
	if locators[0].NodeID != "node-a" {
		t.Fatalf("unexpected locator: %+v", locators[0])
	}
	// v5: templateCleanupLocator no longer has Objects/SnapshotPath fields —
	// cubelet derives everything from its local catalog.
}

// When no replica rows survive (e.g. snapshot ready never propagated to
// replica table) the cleanup planner falls back to whatever locators the
// caller passed in (typically the origin node). Cubelet still resolves the
// objects locally.
func TestSnapshotDeleteLocatorsFallsBackToCallerProvidedLocators(t *testing.T) {
	locators, err := snapshotDeleteLocators(&templateCleanupTargets{
		Locators: []templateCleanupLocator{{
			NodeID: "node-a",
			NodeIP: "10.0.0.1",
		}},
	})
	if err != nil {
		t.Fatalf("snapshotDeleteLocators returned error: %v", err)
	}
	if len(locators) != 1 {
		t.Fatalf("unexpected locators: %+v", locators)
	}
	// v5: locators carry only (NodeID, NodeIP); cubelet derives Objects /
	// SnapshotPath from its local catalog.
}

func TestSnapshotDeleteLocatorsCubestorIncludesEveryHealthyNode(t *testing.T) {
	origNodes := cubestorCleanupNodes
	t.Cleanup(func() { cubestorCleanupNodes = origNodes })
	cubestorCleanupNodes = func(string) []*node.Node {
		return []*node.Node{
			testNode("node-a", "10.0.0.1"),
			testNode("node-b", "10.0.0.2"),
			testNode("node-c", "10.0.0.3"),
		}
	}

	locators, err := snapshotDeleteLocators(&templateCleanupTargets{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Snapshot: &models.SnapshotRecord{
			SnapshotID:   "snap-cubestor",
			Backend:      constants.SnapshotBackendCubestor,
			OriginNodeID: "node-a",
			OriginNodeIP: "10.0.0.1",
		},
		Replicas: []models.TemplateReplica{{
			TemplateID: "snap-cubestor",
			NodeID:     "node-a",
			NodeIP:     "10.0.0.1",
		}},
	})
	if err != nil {
		t.Fatalf("snapshotDeleteLocators returned error: %v", err)
	}
	if len(locators) != 3 || locators[0].NodeID != "node-a" || locators[1].NodeID != "node-b" || locators[2].NodeID != "node-c" {
		t.Fatalf("cubestor snapshot locators = %+v, want node-a, node-b, node-c", locators)
	}

	// Non-cubestor backends still clean up only replica nodes.
	xfsLocators, err := snapshotDeleteLocators(&templateCleanupTargets{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Snapshot: &models.SnapshotRecord{
			SnapshotID: "snap-xfs",
			Backend:    constants.SnapshotBackendXFS,
		},
		Replicas: []models.TemplateReplica{{
			TemplateID: "snap-xfs",
			NodeID:     "node-a",
			NodeIP:     "10.0.0.1",
		}},
	})
	if err != nil {
		t.Fatalf("snapshotDeleteLocators(xfs) returned error: %v", err)
	}
	if len(xfsLocators) != 1 || xfsLocators[0].NodeID != "node-a" {
		t.Fatalf("xfs snapshot locators = %+v, want only node-a", xfsLocators)
	}
}

func TestValidateSnapshotMetricsRejectsMissingKeys(t *testing.T) {
	err := validateSnapshotMetrics(map[string]uint64{
		"total_bytes": 1024,
		"used_bytes":  256,
	})
	if err == nil {
		t.Fatal("expected validateSnapshotMetrics to fail")
	}
	if !strings.Contains(err.Error(), "volume_count") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDeleteSnapshotTombstonesWhenRuntimeRefsExist(t *testing.T) {
	db := snapshotReservationTestDB(t)
	if err := db.Create(&models.SnapshotRecord{SnapshotID: "snap-in-use", Status: StatusReady}).Error; err != nil {
		t.Fatal(err)
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var tombstoneStatus string
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		status := StatusReady
		if tombstoneStatus != "" {
			status = tombstoneStatus
		}
		return &models.SnapshotRecord{
			SnapshotID: snapshotID,
			Status:     status,
		}, nil
	})
	patches.ApplyFunc(getActiveSnapshotJobByResourceID, func(ctx context.Context, resourceID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(discoverTemplateCleanupTargets, func(ctx context.Context, templateID, instanceType string) (*templateCleanupTargets, error) {
		return &templateCleanupTargets{
			InstanceType: "cubebox",
			Replicas: []models.TemplateReplica{{
				TemplateID: templateID,
				NodeID:     "node-a",
			}},
			Locators: []templateCleanupLocator{{
				NodeID: "node-a",
			}},
		}, nil
	})
	patches.ApplyFunc(isTemplateInUse, func(ctx context.Context, templateID, instanceType string) (bool, error) {
		return true, nil
	})
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		return 1, nil
	}
	patches.ApplyFunc(updateSnapshotFieldsTx, func(tx *gorm.DB, snapshotID string, values map[string]any) error {
		if status, ok := values["status"].(string); ok {
			tombstoneStatus = status
		}
		return nil
	})
	patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {})

	sentinel := errors.New("sentinel: reached nextSnapshotAttempt past tombstone path")
	patches.ApplyFunc(nextSnapshotAttempt, func(ctx context.Context, snapshotID string) (int32, string, error) {
		return 0, "", sentinel
	})

	info, err := DeleteSnapshot(context.Background(), "req-delete", "snap-in-use", "cubebox")
	if err != nil {
		t.Fatalf("DeleteSnapshot returned error: %v", err)
	}
	if errors.Is(err, sentinel) {
		t.Fatalf("DeleteSnapshot reached nextSnapshotAttempt despite active runtime refs: %v", err)
	}
	if info == nil || info.Status != JobStatusReady {
		t.Fatalf("job info = %#v, want READY tombstone", info)
	}
	if tombstoneStatus != StatusDeleted {
		t.Fatalf("status = %q, want %q", tombstoneStatus, StatusDeleted)
	}
}

func TestDeleteSnapshotWithZeroRefsStartsPhysicalDelete(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady, OriginNodeID: "node-a"}, nil
	})
	patches.ApplyFunc(getActiveSnapshotJobByResourceID, func(ctx context.Context, resourceID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(discoverTemplateCleanupTargets, func(ctx context.Context, templateID, instanceType string) (*templateCleanupTargets, error) {
		return &templateCleanupTargets{InstanceType: "cubebox"}, nil
	})
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		return 0, nil
	}

	sentinel := errors.New("sentinel: reached nextSnapshotAttempt for zero-ref delete")
	patches.ApplyFunc(nextSnapshotAttempt, func(ctx context.Context, snapshotID string) (int32, string, error) {
		return 0, "", sentinel
	})

	_, err := DeleteSnapshot(context.Background(), "req-delete", "snap-idle", "cubebox")
	if !errors.Is(err, sentinel) {
		t.Fatalf("DeleteSnapshot error = %v, want zero-ref physical delete sentinel", err)
	}
}

func TestDeleteSnapshotZeroRefBroadcastsAtDeleting(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady, OriginNodeID: "node-a"}, nil
	})
	patches.ApplyFunc(getActiveSnapshotJobByResourceID, func(ctx context.Context, resourceID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(discoverTemplateCleanupTargets, func(ctx context.Context, templateID, instanceType string) (*templateCleanupTargets, error) {
		return &templateCleanupTargets{InstanceType: "cubebox"}, nil
	})
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		return 0, nil
	}
	patches.ApplyFunc(insertSnapshotDeleteJob, func(ctx context.Context, requestID, snapshotID, originNodeID, instanceType string) (string, error) {
		return "job-idle", nil
	})
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return &sandboxtypes.TemplateImageJobInfo{JobID: jobID}, nil
	})
	sentinel := errors.New("sentinel: physical delete reached")
	patches.ApplyFunc(executeSnapshotDeleteJob, func(ctx context.Context, info *sandboxtypes.TemplateImageJobInfo, snapshotID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return nil, sentinel
	})
	origPublish := publishTemplateCacheInvalidated
	t.Cleanup(func() { publishTemplateCacheInvalidated = origPublish })
	var published []string
	publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
		published = append(published, templateID)
	}

	_, err := DeleteSnapshot(context.Background(), "req-delete", "snap-idle", "cubebox")
	if !errors.Is(err, sentinel) {
		t.Fatalf("DeleteSnapshot error = %v, want sentinel", err)
	}
	if len(published) != 1 || published[0] != "snap-idle" {
		t.Fatalf("published = %v, want [snap-idle]", published)
	}
}

func TestDeleteSnapshotReusedRequestStillBroadcasts(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(ensureSnapshotRemoteSettled, func(*models.SnapshotRecord, string) error {
		return nil
	})
	patches.ApplyFunc(waitForCubestorSnapshotRemoteSettled, func(context.Context, string) error {
		return nil
	})
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return &models.TemplateImageJob{
			JobID:       "job-existing",
			Operation:   JobOperationSnapshotDelete,
			RequestJSON: `{"request_id":"req-reuse","snapshot_id":"snap-reuse"}`,
		}, nil
	})
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		return &sandboxtypes.TemplateImageJobInfo{JobID: jobID}, nil
	})
	patches.ApplyFunc(resumeSnapshotDeleteJob, func(context.Context, *sandboxtypes.TemplateImageJobInfo, snapshotDeleteJobRequest) (*sandboxtypes.TemplateImageJobInfo, error) {
		return &sandboxtypes.TemplateImageJobInfo{JobID: "job-existing"}, nil
	})
	var locallyInvalidated []string
	patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {
		locallyInvalidated = append(locallyInvalidated, templateID)
	})

	origPublish := publishTemplateCacheInvalidated
	t.Cleanup(func() { publishTemplateCacheInvalidated = origPublish })
	var published []string
	publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
		published = append(published, templateID)
	}

	_, err := DeleteSnapshot(context.Background(), "req-reuse", "snap-reuse", "cubebox")
	if err != nil {
		t.Fatalf("DeleteSnapshot returned error: %v", err)
	}
	if len(locallyInvalidated) != 1 || locallyInvalidated[0] != "snap-reuse" {
		t.Fatalf("local invalidation = %v, want [snap-reuse]", locallyInvalidated)
	}
	if len(published) != 1 || published[0] != "snap-reuse" {
		t.Fatalf("reused delete request must still broadcast, got %v", published)
	}
}

func TestGlobalSnapshotDeleteAbortsWhenCrossNodeRuntimeRefReappears(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		if snapshotID != "snap-global" {
			t.Fatalf("snapshotID = %q, want snap-global", snapshotID)
		}
		return 1, nil
	}

	sentinel := errors.New("delete returned to tombstone")
	origTx := withStoreTx
	t.Cleanup(func() { withStoreTx = origTx })
	withStoreTx = func(ctx context.Context, fn func(*gorm.DB) error) error {
		return sentinel
	}

	err := abortSnapshotDeleteIfRefsReappeared(context.Background(), "job-delete", "snap-global")
	if !errors.Is(err, sentinel) {
		t.Fatalf("abortSnapshotDeleteIfRefsReappeared error = %v, want %v", err, sentinel)
	}
}

func TestRunSnapshotDeleteJobCleansTemplateJobs(t *testing.T) {
	origReplicaCleanup := runReplicaCleanup
	origMetadataCleanup := runMetadataCleanup
	origJobCleanup := runTemplateJobCleanup
	origArtifactCleanup := runArtifactCleanup
	origReferenceCleanup := runSnapshotReferenceCleanup
	t.Cleanup(func() {
		runReplicaCleanup = origReplicaCleanup
		runMetadataCleanup = origMetadataCleanup
		runTemplateJobCleanup = origJobCleanup
		runArtifactCleanup = origArtifactCleanup
		runSnapshotReferenceCleanup = origReferenceCleanup
	})

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	jobsCleaned := false
	metadataCleaned := false
	referencesReleased := false
	artifactCleaned := false
	patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error {
		return nil
	})
	patches.ApplyFunc(discoverTemplateCleanupTargets, func(ctx context.Context, templateID, instanceType string) (*templateCleanupTargets, error) {
		return &templateCleanupTargets{ArtifactIDs: map[string]struct{}{"rfs-snapshot": {}}}, nil
	})
	patches.ApplyFunc(snapshotDeleteLocators, func(targets *templateCleanupTargets) ([]templateCleanupLocator, error) {
		return nil, nil
	})
	patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {})
	origPublish := publishTemplateCacheInvalidated
	t.Cleanup(func() { publishTemplateCacheInvalidated = origPublish })
	var published []string
	publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
		published = append(published, templateID)
	}
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		return 0, nil
	}
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		return nil
	}
	runMetadataCleanup = func(ctx context.Context, templateID string) error {
		metadataCleaned = true
		return nil
	}
	runSnapshotReferenceCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		referencesReleased = true
		return nil
	}
	runArtifactCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		if !referencesReleased || metadataCleaned {
			t.Fatal("artifact cleanup must run after reference release and before metadata removal")
		}
		if _, ok := targets.ArtifactIDs["rfs-snapshot"]; !ok {
			t.Fatal("artifact cleanup lost the snapshot rootfs reference")
		}
		artifactCleaned = true
		return nil
	}
	runTemplateJobCleanup = func(ctx context.Context, templateID string) error {
		if templateID != "snap-del" {
			t.Fatalf("runTemplateJobCleanup templateID = %q, want snap-del", templateID)
		}
		jobsCleaned = true
		return nil
	}

	if err := runSnapshotDeleteJob(context.Background(), "job-del", "snap-del"); err != nil {
		t.Fatalf("runSnapshotDeleteJob returned error: %v", err)
	}
	if !artifactCleaned {
		t.Fatal("expected snapshot artifact cleanup")
	}
	if !jobsCleaned {
		t.Fatal("expected runTemplateJobCleanup to be called")
	}
	if len(published) != 1 || published[0] != "snap-del" {
		t.Fatalf("published = %v, want [snap-del]", published)
	}
}

func TestRunSnapshotDeleteJobAbortsWhenRefsReappeared(t *testing.T) {
	origReplicaCleanup := runReplicaCleanup
	t.Cleanup(func() { runReplicaCleanup = origReplicaCleanup })

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var status string
	origTx := withStoreTx
	t.Cleanup(func() { withStoreTx = origTx })
	withStoreTx = func(ctx context.Context, fn func(*gorm.DB) error) error {
		return fn(&gorm.DB{})
	}
	patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error {
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJobTx, func(tx *gorm.DB, jobID string, fields map[string]any) error {
		return nil
	})
	patches.ApplyFunc(discoverTemplateCleanupTargets, func(ctx context.Context, templateID, instanceType string) (*templateCleanupTargets, error) {
		return &templateCleanupTargets{}, nil
	})
	patches.ApplyFunc(snapshotDeleteLocators, func(targets *templateCleanupTargets) ([]templateCleanupLocator, error) {
		return nil, nil
	})
	patches.ApplyFunc(updateSnapshotFieldsTx, func(tx *gorm.DB, snapshotID string, values map[string]any) error {
		if s, ok := values["status"].(string); ok {
			status = s
		}
		return nil
	})
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		return 1, nil
	}
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		t.Fatal("must not physically clean up when a runtime ref reappeared")
		return nil
	}
	origPublish := publishTemplateCacheInvalidated
	t.Cleanup(func() { publishTemplateCacheInvalidated = origPublish })
	var published []string
	publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
		published = append(published, templateID)
	}

	err := runSnapshotDeleteJob(context.Background(), "job-del", "snap-late-ref")
	if err == nil {
		t.Fatal("expected abort when refs reappeared")
	}
	if status != StatusDeleted {
		t.Fatalf("status = %q, want %q", status, StatusDeleted)
	}
	if len(published) != 0 {
		t.Fatalf("published = %v, want none before physical cleanup", published)
	}
}

func TestExecuteSnapshotDeleteJobReturnsReadyWithoutJobLookup(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(claimSnapshotJobExecution, func(ctx context.Context, jobID, phase string, progress int32) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(runSnapshotDeleteJob, func(ctx context.Context, jobID, snapshotID string) error {
		return nil
	})
	getJobInfoCallCount := 0
	patches.ApplyFunc(GetTemplateImageJobInfo, func(ctx context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
		getJobInfoCallCount++
		return nil, nil
	})

	info, err := executeSnapshotDeleteJob(context.Background(), &sandboxtypes.TemplateImageJobInfo{
		JobID:      "job-del",
		TemplateID: "snap-del",
		Status:     JobStatusPending,
	}, "snap-del")
	if err != nil {
		t.Fatalf("executeSnapshotDeleteJob returned error: %v", err)
	}
	if info == nil {
		t.Fatal("expected non-nil job info")
	}
	if info.JobID != "job-del" {
		t.Fatalf("jobID = %q, want %q", info.JobID, "job-del")
	}
	if info.TemplateID != "snap-del" {
		t.Fatalf("templateID = %q, want %q", info.TemplateID, "snap-del")
	}
	if info.Status != JobStatusReady {
		t.Fatalf("status = %q, want %q", info.Status, JobStatusReady)
	}
	if info.Phase != JobPhaseReady {
		t.Fatalf("phase = %q, want %q", info.Phase, JobPhaseReady)
	}
	if info.Progress != 100 {
		t.Fatalf("progress = %d, want 100", info.Progress)
	}
	if getJobInfoCallCount != 0 {
		t.Fatalf("GetTemplateImageJobInfo called %d time(s), want 0", getJobInfoCallCount)
	}
}

func TestFailSnapshotCreateJobSettlesRemoteStatus(t *testing.T) {
	successCommitRsp := &cubeboxv1.CommitSandboxResponse{
		Ret:          &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		SnapshotPath: "/data/snapshots/snap-1",
		SnapshotMode: string(snapshotmode.FsOnly),
	}
	failedCommitRsp := &cubeboxv1.CommitSandboxResponse{
		Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_GrpcError, RetMsg: "commit failed"},
	}

	cases := []struct {
		name             string
		backend          string
		commitRsp        *cubeboxv1.CommitSandboxResponse
		cleanupErr       error
		cleanupRetCode   errorcodev1.ErrorCode
		statusRsp        *snapshotv1.StatusResponse
		statusErr        error
		wantStatusQuery  bool
		wantRemoteStatus string
		wantHasRemote    bool
		wantWatch        bool
	}{
		{
			name:             "cubestor pre-commit failure with cleanup success settles failed",
			backend:          constants.SnapshotBackendCubestor,
			wantRemoteStatus: constants.RemoteStatusFailed,
			wantHasRemote:    true,
		},
		{
			name:             "jfs commit error response with cleanup failure still settles failed",
			backend:          constants.SnapshotBackendJFS,
			commitRsp:        failedCommitRsp,
			cleanupErr:       errors.New("cleanup timeout"),
			wantRemoteStatus: constants.RemoteStatusFailed,
			wantHasRemote:    true,
		},
		{
			name:             "jfs lost commit response with cleanup failure and running writeback hands off to remotestatus",
			backend:          constants.SnapshotBackendJFS,
			cleanupErr:       errors.New("cleanup timeout"),
			statusRsp:        &snapshotv1.StatusResponse{State: constants.RemoteStatusRunning},
			wantStatusQuery:  true,
			wantRemoteStatus: constants.RemoteStatusInProgress,
			wantHasRemote:    true,
			wantWatch:        true,
		},
		{
			name:             "jfs lost commit response with cleanup failure and status query error hands off to remotestatus",
			backend:          constants.SnapshotBackendJFS,
			cleanupErr:       errors.New("cleanup timeout"),
			statusErr:        errors.New("node unreachable"),
			wantStatusQuery:  true,
			wantRemoteStatus: constants.RemoteStatusInProgress,
			wantHasRemote:    true,
			wantWatch:        true,
		},
		{
			name:             "jfs lost commit response with cleanup failure and ready writeback settles ready",
			backend:          constants.SnapshotBackendJFS,
			cleanupErr:       errors.New("cleanup timeout"),
			statusRsp:        &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true},
			wantStatusQuery:  true,
			wantRemoteStatus: constants.RemoteStatusReady,
			wantHasRemote:    true,
		},
		{
			name:             "cubestor lost commit response with cleanup failure and missing catalog settles failed",
			backend:          constants.SnapshotBackendCubestor,
			cleanupErr:       errors.New("cleanup timeout"),
			statusRsp:        &snapshotv1.StatusResponse{State: constants.RemoteStatusFailed},
			wantStatusQuery:  true,
			wantRemoteStatus: constants.RemoteStatusFailed,
			wantHasRemote:    true,
		},
		{
			name:          "xfs failure leaves remote_status unset",
			backend:       constants.SnapshotBackendXFS,
			wantHasRemote: false,
		},
		{
			name:             "cubestor post-commit failure with successful cleanup settles failed",
			backend:          constants.SnapshotBackendCubestor,
			commitRsp:        successCommitRsp,
			wantRemoteStatus: constants.RemoteStatusFailed,
			wantHasRemote:    true,
		},
		{
			name:             "cubestor post-commit failure with busy cleanup queries cubelet and hands off to remotestatus",
			backend:          constants.SnapshotBackendCubestor,
			commitRsp:        successCommitRsp,
			cleanupErr:       errors.New("volume is in use"),
			statusRsp:        &snapshotv1.StatusResponse{State: constants.RemoteStatusRunning},
			wantStatusQuery:  true,
			wantRemoteStatus: constants.RemoteStatusInProgress,
			wantHasRemote:    true,
			wantWatch:        true,
		},
		{
			name:             "jfs post-commit failure with non-success cleanup queries cubelet and hands off to remotestatus",
			backend:          constants.SnapshotBackendJFS,
			commitRsp:        successCommitRsp,
			cleanupRetCode:   errorcodev1.ErrorCode_GrpcError,
			statusRsp:        &snapshotv1.StatusResponse{State: constants.RemoteStatusRunning},
			wantStatusQuery:  true,
			wantRemoteStatus: constants.RemoteStatusInProgress,
			wantHasRemote:    true,
			wantWatch:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			var snapFields map[string]any
			statusQueried := false
			watchCalled := false
			var watchedBackend string

			patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
			patches.ApplyFunc(cubelet.CleanupTemplate, func(ctx context.Context, calleeEp string, req *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
				if tc.cleanupErr != nil {
					return nil, tc.cleanupErr
				}
				code := tc.cleanupRetCode
				if code == 0 {
					code = errorcodev1.ErrorCode_Success
				}
				return &cubeboxv1.CleanupTemplateResponse{
					Ret: &errorcodev1.Ret{RetCode: code},
				}, nil
			})
			patches.ApplyFunc(cubelet.SnapshotStatus, func(ctx context.Context, calleeEp string, req *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
				statusQueried = true
				return tc.statusRsp, tc.statusErr
			})
			patches.ApplyFunc(deleteReplicasByTemplateID, func(ctx context.Context, templateID string) error { return nil })
			patches.ApplyFunc(updateSnapshotFields, func(ctx context.Context, templateID string, fields map[string]any) error {
				snapFields = fields
				return nil
			})
			patches.ApplyFunc(updateTemplateImageJob, func(ctx context.Context, jobID string, fields map[string]any) error { return nil })
			patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {})
			patches.ApplyFunc(remotestatus.WatchSnapshot, func(ctx context.Context, snapshotID, nodeID, nodeIP, backend string) {
				watchCalled = true
				watchedBackend = backend
			})

			err := failSnapshotCreateJob(context.Background(), "job-1", "snap-1", "10.0.0.1", "/data/snapshots/snap-1", tc.commitRsp, errors.New("boom"), tc.backend)
			if err != nil {
				t.Fatalf("failSnapshotCreateJob returned error: %v", err)
			}
			if statusQueried != tc.wantStatusQuery {
				t.Fatalf("SnapshotStatus queried=%v, want %v", statusQueried, tc.wantStatusQuery)
			}
			if snapFields["status"] != StatusFailed {
				t.Fatalf("status=%v, want %s", snapFields["status"], StatusFailed)
			}
			gotRemote, ok := snapFields["remote_status"]
			if ok != tc.wantHasRemote {
				t.Fatalf("has remote_status=%v (val=%v), want %v", ok, gotRemote, tc.wantHasRemote)
			}
			if tc.wantHasRemote && gotRemote != tc.wantRemoteStatus {
				t.Fatalf("remote_status=%v, want %s", gotRemote, tc.wantRemoteStatus)
			}
			if watchCalled != tc.wantWatch {
				t.Fatalf("WatchSnapshot called=%v, want %v", watchCalled, tc.wantWatch)
			}
			if tc.wantWatch {
				if watchedBackend != tc.backend {
					t.Fatalf("watchedBackend=%q, want %q", watchedBackend, tc.backend)
				}
			}
		})
	}
}

func TestRollbackNodeAllowed(t *testing.T) {
	for _, tc := range []struct {
		backend, status string
		allowRemote     bool
	}{
		{constants.SnapshotBackendCubestor, constants.RemoteStatusReady, true},
		{constants.SnapshotBackendCubestor, constants.RemoteStatusPending, false},
		{constants.SnapshotBackendCubestor, constants.RemoteStatusInProgress, false},
		{constants.SnapshotBackendCubestor, constants.RemoteStatusFailed, false},
		{constants.SnapshotBackendCubestor, "", false},
		{constants.SnapshotBackendJFS, constants.RemoteStatusReady, true},
		{constants.SnapshotBackendJFS, constants.RemoteStatusPending, false},
		{constants.SnapshotBackendJFS, constants.RemoteStatusInProgress, false},
		{constants.SnapshotBackendJFS, constants.RemoteStatusFailed, false},
		{constants.SnapshotBackendJFS, "", false},
		{constants.SnapshotBackendXFS, constants.RemoteStatusReady, false},
	} {
		t.Run(tc.backend+"/"+tc.status, func(t *testing.T) {
			rec := &models.SnapshotRecord{OriginNodeID: "a", Backend: tc.backend, RemoteStatus: tc.status}
			require.True(t, rollbackNodeAllowed(rec, "a"))
			require.Equal(t, tc.allowRemote, rollbackNodeAllowed(rec, "b"))
			require.True(t, rollbackNodeAllowed(rec, ""))
			require.True(t, rollbackNodeAllowed(&models.SnapshotRecord{Backend: tc.backend, RemoteStatus: tc.status}, "b"))
		})
	}
}

func TestRollbackSandboxToSnapshotCrossNodeAdmission(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	marshalFacts := func(f *nodemeta.HostFacts) string {
		if f == nil {
			return ""
		}
		raw, err := json.Marshal(f)
		require.NoError(t, err)
		return string(raw)
	}

	originBase := &nodemeta.HostFacts{
		CPUIDHash:         "sha256:cpu-intel",
		HostKernelRelease: "5.15.0",
	}

	for _, tc := range []struct {
		name           string
		rec            *models.SnapshotRecord
		sandboxNodeID  string
		sandboxNodeIP  string
		nodes          []*node.Node
		wantAdmitted   bool
		wantErrContain string
		wantErrExclude string
	}{
		{
			name: "ready cubestor compatible target admitted",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
			},
			sandboxNodeID: "node-b",
			sandboxNodeIP: "10.0.0.2",
			nodes: []*node.Node{
				{InsID: "node-b", IP: "10.0.0.2", Healthy: true, HostFacts: &nodemeta.HostFacts{
					CPUIDHash:         "sha256:cpu-intel",
					HostKernelRelease: "5.15.0",
				}},
			},
			wantAdmitted: true,
		},
		{
			name: "ready cubestor same machine type waives kernel release",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
				OriginMachineType:   "intel-m6",
			},
			sandboxNodeID: "node-b",
			sandboxNodeIP: "10.0.0.2",
			nodes: []*node.Node{
				{
					InsID:      "node-b",
					IP:         "10.0.0.2",
					Healthy:    true,
					HostFacts:  &nodemeta.HostFacts{CPUIDHash: "sha256:cpu-intel", HostKernelRelease: "6.6.0"},
					NodeLabels: map[string]string{constants.LabelMachineType: "intel-m6"},
				},
			},
			wantAdmitted: true,
		},
		{
			name: "ready cubestor incompatible cpuid rejected",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
			},
			sandboxNodeID: "node-b",
			sandboxNodeIP: "10.0.0.2",
			nodes: []*node.Node{
				{InsID: "node-b", IP: "10.0.0.2", Healthy: true, HostFacts: &nodemeta.HostFacts{
					CPUIDHash:         "sha256:cpu-amd",
					HostKernelRelease: "5.15.0",
				}},
			},
			wantAdmitted:   false,
			wantErrContain: "cpuid_hash",
		},
		{
			name: "ready cubestor incompatible machine type rejected",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
				OriginMachineType:   "intel-m6",
			},
			sandboxNodeID: "node-b",
			sandboxNodeIP: "10.0.0.2",
			nodes: []*node.Node{
				{
					InsID:      "node-b",
					IP:         "10.0.0.2",
					Healthy:    true,
					HostFacts:  &nodemeta.HostFacts{CPUIDHash: "sha256:cpu-intel", HostKernelRelease: "5.15.0"},
					NodeLabels: map[string]string{constants.LabelMachineType: "amd-k66"},
				},
			},
			wantAdmitted:   false,
			wantErrContain: "machine_type",
		},
		{
			name: "ready cubestor tainted target rejected",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
			},
			sandboxNodeID: "node-b",
			sandboxNodeIP: "10.0.0.2",
			nodes: []*node.Node{
				{InsID: "node-b", IP: "10.0.0.2", Healthy: true, HostFacts: &nodemeta.HostFacts{
					CPUIDHash:         "sha256:cpu-intel",
					HostKernelRelease: "5.15.0",
					KVMModuleTaint:    "OE",
				}},
			},
			wantAdmitted:   false,
			wantErrContain: "kvm_module_taint",
		},
		{
			name: "ready cubestor missing origin host facts rejected",
			rec: &models.SnapshotRecord{
				SnapshotID:      "snap-1",
				Status:          StatusReady,
				OriginSandboxID: "sb-1",
				OriginNodeID:    "node-a",
				OriginNodeIP:    "10.0.0.1",
				Backend:         constants.SnapshotBackendCubestor,
				RemoteStatus:    constants.RemoteStatusReady,
			},
			sandboxNodeID: "node-b",
			sandboxNodeIP: "10.0.0.2",
			nodes: []*node.Node{
				{InsID: "node-b", IP: "10.0.0.2", Healthy: true, HostFacts: originBase},
			},
			wantAdmitted:   false,
			wantErrContain: RestoreCompatReasonOriginFingerprintUnknown,
		},
		{
			name: "ready cubestor unknown target node rejected",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
			},
			sandboxNodeID:  "node-b",
			sandboxNodeIP:  "10.0.0.2",
			wantAdmitted:   false,
			wantErrContain: RestoreCompatReasonTargetNodeUnknown,
		},
		{
			name: "not ready cubestor rejected with remote_status reason",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendCubestor,
				RemoteStatus:        constants.RemoteStatusPending,
				OriginHostFactsJSON: marshalFacts(originBase),
			},
			sandboxNodeID:  "node-b",
			sandboxNodeIP:  "10.0.0.2",
			wantAdmitted:   false,
			wantErrContain: "remote_status=pending",
			wantErrExclude: "is pinned to node",
		},
		{
			name: "xfs cross-node rejected as pinned",
			rec: &models.SnapshotRecord{
				SnapshotID:          "snap-1",
				Status:              StatusReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginNodeIP:        "10.0.0.1",
				Backend:             constants.SnapshotBackendXFS,
				RemoteStatus:        constants.RemoteStatusReady,
				OriginHostFactsJSON: marshalFacts(originBase),
			},
			sandboxNodeID:  "node-b",
			sandboxNodeIP:  "10.0.0.2",
			wantAdmitted:   false,
			wantErrContain: "is pinned to node",
		},
		{
			name: "same-node rollback skips cross-node compatibility gate",
			rec: &models.SnapshotRecord{
				SnapshotID:      "snap-1",
				Status:          StatusReady,
				OriginSandboxID: "sb-1",
				OriginNodeID:    "node-a",
				OriginNodeIP:    "10.0.0.1",
				Backend:         constants.SnapshotBackendXFS,
			},
			sandboxNodeID: "node-a",
			sandboxNodeIP: "10.0.0.1",
			wantAdmitted:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restoreCache := localcache.ResetNodeCacheForTest()
			defer restoreCache()
			for _, n := range tc.nodes {
				localcache.SetNodeForTest(n)
			}

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			var createdRecord *models.TemplateImageJob
			var executedNodeID string

			patches.ApplyFunc(getTemplateImageJobByRequestID, func(context.Context, string) (*models.TemplateImageJob, error) {
				return nil, gorm.ErrRecordNotFound
			})
			patches.ApplyFunc(getSnapshotRecord, func(context.Context, string) (*models.SnapshotRecord, error) {
				return tc.rec, nil
			})
			patches.ApplyFunc(rejectRollbackMountDrift, func(context.Context, string, *models.SnapshotRecord) error {
				return nil
			})
			patches.ApplyFunc(getSandboxData, func(context.Context, string, string) (*sandboxtypes.SandboxData, error) {
				return &sandboxtypes.SandboxData{HostID: tc.sandboxNodeID, HostIP: tc.sandboxNodeIP}, nil
			})
			patches.ApplyFunc(getActiveSnapshotJobBySandboxID, func(context.Context, string) (*models.TemplateImageJob, error) {
				return nil, gorm.ErrRecordNotFound
			})
			patches.ApplyFunc(getActiveSnapshotJobByResourceID, func(context.Context, string) (*models.TemplateImageJob, error) {
				return nil, gorm.ErrRecordNotFound
			})
			patches.ApplyFunc(ensureSnapshotNodeWritable, func(context.Context, string, string, bool) error {
				return nil
			})
			patches.ApplyFunc(getSnapshotReadyReplica, func(_ context.Context, _ string, preferredNodeID string) (ReplicaStatus, error) {
				require.Equal(t, tc.rec.OriginNodeID, preferredNodeID)
				return ReplicaStatus{NodeID: tc.rec.OriginNodeID, NodeIP: tc.rec.OriginNodeIP, Status: ReplicaStatusReady}, nil
			})
			patches.ApplyFunc(allocateNextRollbackGen, func(context.Context, string) (uint32, error) {
				return 2, nil
			})
			patches.ApplyFunc(nextSnapshotAttempt, func(context.Context, string) (int32, string, error) {
				return 1, "", nil
			})
			patches.ApplyFunc(createSnapshotRollbackJob, func(_ context.Context, _ string, record *models.TemplateImageJob) error {
				createdRecord = record
				return nil
			})
			patches.ApplyFunc(GetTemplateImageJobInfo, func(_ context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
				return &sandboxtypes.TemplateImageJobInfo{JobID: jobID, Status: JobStatusPending}, nil
			})
			patches.ApplyFunc(executeSnapshotRollbackJob, func(_ context.Context, info *sandboxtypes.TemplateImageJobInfo, _, _, nodeID, _ string, _ uint32, _ uint64, _ string) (*sandboxtypes.TemplateImageJobInfo, error) {
				executedNodeID = nodeID
				return &sandboxtypes.TemplateImageJobInfo{JobID: info.JobID, Status: JobStatusReady}, nil
			})

			info, err := rollbackSandboxToSnapshot(context.Background(), "req-rb-1", "sb-1", "snap-1", "cubebox", "")
			if tc.wantAdmitted {
				require.NoError(t, err)
				require.NotNil(t, info)
				require.NotNil(t, createdRecord)
				require.Equal(t, tc.sandboxNodeID, createdRecord.NodeID)
				require.Equal(t, tc.sandboxNodeID, executedNodeID)
				return
			}
			require.Error(t, err)
			require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
			if tc.wantErrContain != "" {
				require.Contains(t, err.Error(), tc.wantErrContain)
			}
			if tc.wantErrExclude != "" {
				require.NotContains(t, err.Error(), tc.wantErrExclude)
			}
			require.Nil(t, createdRecord)
		})
	}
}

func TestRollbackSandboxToSnapshotCrossNodeRetryReusesJob(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	payload, err := marshalSnapshotRollbackRequest(
		"req-cross-retry", "sb-1", "snap-1", "node-b", "10.0.0.2", 2, 0, constants.SnapshotBackendCubestor,
	)
	require.NoError(t, err)

	for _, tc := range []struct {
		name           string
		initialStatus  string
		wantRunCalled  bool
		wantFinalState string
	}{
		{
			name:           "pending cross-node job resumes without replica lookup on target node",
			initialStatus:  JobStatusPending,
			wantRunCalled:  true,
			wantFinalState: JobStatusReady,
		},
		{
			name:           "ready cross-node job resolves idempotently without replica lookup",
			initialStatus:  JobStatusReady,
			wantRunCalled:  false,
			wantFinalState: JobStatusReady,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			// Snapshot record and replica exist ONLY on origin node-a, not node-b.
			// If the retry path still calls getSnapshotReadyReplica(..., "node-b"),
			// this real lookup fails with ErrTemplateHasNoReadyReplica.
			patches.ApplyFunc(getSnapshotRecord, func(context.Context, string) (*models.SnapshotRecord, error) {
				return &models.SnapshotRecord{
					SnapshotID:   "snap-1",
					Status:       StatusReady,
					OriginNodeID: "node-a",
					OriginNodeIP: "10.0.0.1",
					Backend:      constants.SnapshotBackendCubestor,
					RemoteStatus: constants.RemoteStatusReady,
				}, nil
			})
			patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
				return []models.TemplateReplica{
					{TemplateID: "snap-1", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
				}, nil
			})
			patches.ApplyFunc(getTemplateImageJobByRequestID, func(context.Context, string) (*models.TemplateImageJob, error) {
				return &models.TemplateImageJob{
					JobID:       "job-cross-1",
					Operation:   JobOperationSnapshotRollback,
					TemplateID:  "snap-1",
					NodeID:      "node-b",
					NodeIP:      "10.0.0.2",
					RequestJSON: payload,
				}, nil
			})
			calls := 0
			patches.ApplyFunc(GetTemplateImageJobInfo, func(_ context.Context, jobID string) (*sandboxtypes.TemplateImageJobInfo, error) {
				calls++
				status := tc.initialStatus
				if calls > 1 {
					status = JobStatusReady
				}
				return &sandboxtypes.TemplateImageJobInfo{
					JobID:      jobID,
					RequestID:  "req-cross-retry",
					TemplateID: "snap-1",
					SandboxID:  "sb-1",
					Status:     status,
				}, nil
			})
			patches.ApplyFunc(claimSnapshotJobExecution, func(context.Context, string, string, int32) (bool, error) {
				return true, nil
			})

			runCalled := false
			var runNodeID string
			patches.ApplyFunc(runSnapshotRollbackJob, func(_ context.Context, _, _, _, nodeID, _ string, _ uint32, _ uint64, _ string) error {
				runCalled = true
				runNodeID = nodeID
				return nil
			})

			info, err := rollbackSandboxToSnapshot(context.Background(), "req-cross-retry", "sb-1", "snap-1", "cubebox", "")
			require.NoError(t, err)
			require.NotNil(t, info)
			require.Equal(t, tc.wantFinalState, info.Status)
			require.Equal(t, tc.wantRunCalled, runCalled)
			if tc.wantRunCalled {
				require.Equal(t, "node-b", runNodeID)
			}
		})
	}
}
