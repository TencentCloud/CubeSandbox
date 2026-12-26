// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	_ "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestMatchesSnapshotRecordListOptionsHidesTombstone(t *testing.T) {
	if matchesSnapshotRecordListOptions(&models.SnapshotRecord{Status: StatusDeleted}, ListSnapshotsOptions{}) {
		t.Fatal("DELETED snapshots must be hidden from default list")
	}
	if matchesSnapshotRecordListOptions(&models.SnapshotRecord{Status: StatusDeleting}, ListSnapshotsOptions{}) {
		t.Fatal("DELETING snapshots must be hidden from default list")
	}
	if !matchesSnapshotRecordListOptions(&models.SnapshotRecord{Status: StatusReady}, ListSnapshotsOptions{}) {
		t.Fatal("READY snapshots must remain listed")
	}
	if !matchesSnapshotRecordListOptions(&models.SnapshotRecord{Status: StatusDeleted}, ListSnapshotsOptions{Status: StatusDeleted}) {
		t.Fatal("explicit status filter should still match DELETED")
	}
}

func TestExpireSnapshotRecordTombstonesExpiredSnapshot(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	now := time.Now()
	expiredAt := now.Add(-time.Second)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getActiveSnapshotJobByResourceID, func(context.Context, string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(context.Context, string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: "snap-expired", Status: StatusReady, ExpiresAt: &expiredAt}, nil
	})
	tombstoned := false
	patches.ApplyFunc(tombstoneSnapshotRecord, func(_ context.Context, snapshotID string) error {
		tombstoned = snapshotID == "snap-expired"
		return nil
	})

	if err := expireSnapshotRecord(context.Background(), "snap-expired", now); err != nil {
		t.Fatalf("expireSnapshotRecord: %v", err)
	}
	if !tombstoned {
		t.Fatal("expired snapshot must be tombstoned instead of physically deleted")
	}
}

func TestExpireSnapshotRecordKeepsUnexpiredSnapshot(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	now := time.Now()
	expiresAt := now.Add(time.Second)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(context.Context, string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: "snap-live", Status: StatusReady, ExpiresAt: &expiresAt}, nil
	})
	patches.ApplyFunc(tombstoneSnapshotRecord, func(context.Context, string) error {
		t.Fatal("unexpired snapshot must not be tombstoned")
		return nil
	})

	if err := expireSnapshotRecord(context.Background(), "snap-live", now); err != nil {
		t.Fatalf("expireSnapshotRecord: %v", err)
	}
}

func TestListSnapshotsFiltersBackendBeforePagination(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	oldDB := store.db
	store.db = db
	t.Cleanup(func() {
		store.db = oldDB
		sqlDB.Close()
	})
	require.NoError(t, db.AutoMigrate(&models.SnapshotRecord{}, &models.TemplateReplica{}, &models.SnapshotRuntimeActive{}))

	// Newest first when listed. Interleave other backends and a tombstone
	// so offsets into the unfiltered records cannot produce the same pages.
	rows := []models.SnapshotRecord{
		{SnapshotID: "legacy", Status: StatusReady},
		{SnapshotID: "shared", Status: StatusReady, Backend: "jfs"},
		{SnapshotID: "blank", Status: StatusReady, Backend: "  "},
		{SnapshotID: "gone", Status: StatusDeleted},
		{SnapshotID: "local", Status: StatusReady, Backend: "XFS"},
		{SnapshotID: "future", Status: StatusReady, Backend: "unknown"},
	}
	require.NoError(t, db.Create(&rows).Error)

	ctx := context.Background()
	for _, backend := range []string{"xfs", " CubeCow ", "reflink", "cow", "xfscow"} {
		opts := &ListSnapshotsOptions{Backend: backend, Limit: 2}
		page, next, err := ListSnapshots(ctx, opts)
		require.NoError(t, err)
		require.Len(t, page, 2)
		require.Equal(t, "local", page[0].SnapshotID)
		require.Equal(t, "blank", page[1].SnapshotID)
		require.Equal(t, "2", next)

		opts.NextToken = next
		page, next, err = ListSnapshots(ctx, opts)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.Equal(t, "legacy", page[0].SnapshotID)
		require.Empty(t, page[0].Backend, "filtering must not rewrite the record")
		require.Empty(t, next)
	}

	page, _, err := ListSnapshots(ctx, &ListSnapshotsOptions{Backend: " JuiceFS "})
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "shared", page[0].SnapshotID)
	for _, backend := range []string{"", "   "} {
		page, _, err := ListSnapshots(ctx, &ListSnapshotsOptions{Backend: backend})
		require.NoError(t, err)
		require.Len(t, page, 5, "an absent filter must preserve unknown backends")
	}
}

func TestMatchesSnapshotRecordListOptionsNameMatchesNameOrID(t *testing.T) {
	ready := &models.SnapshotRecord{SnapshotID: "snap-1", DisplayName: "prod", Status: StatusReady}

	// Name matches display name or snapshot ID, case-insensitive.
	for _, name := range []string{"prod", "PROD", "snap-1", "SNAP-1"} {
		if !matchesSnapshotRecordListOptions(ready, ListSnapshotsOptions{Name: name}) {
			t.Fatalf("name %q should match snapshot", name)
		}
	}
	// Substrings and unrelated values never match.
	for _, name := range []string{"pro", "snap-", "tpl-1"} {
		if matchesSnapshotRecordListOptions(ready, ListSnapshotsOptions{Name: name}) {
			t.Fatalf("name %q should not match snapshot", name)
		}
	}
	// name AND backend must both hold.
	if matchesSnapshotRecordListOptions(ready, ListSnapshotsOptions{Name: "prod", Backend: "jfs"}) {
		t.Fatal("name match must not bypass a non-matching backend")
	}
	// A name hit must not resurrect a tombstoned snapshot without status.
	tomb := &models.SnapshotRecord{SnapshotID: "snap-2", DisplayName: "old", Status: StatusDeleted}
	if matchesSnapshotRecordListOptions(tomb, ListSnapshotsOptions{Name: "snap-2"}) {
		t.Fatal("name matching an ID must not expose a DELETED snapshot by default")
	}
}

func TestGetSnapshotInfoHidesTombstone(t *testing.T) {
	for _, status := range []string{StatusDeleted, StatusDeleting} {
		t.Run(status, func(t *testing.T) {
			oldDB := store.db
			store.db = &gorm.DB{}
			defer func() { store.db = oldDB }()

			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
				return &models.SnapshotRecord{SnapshotID: snapshotID, Status: status}, nil
			})

			_, err := GetSnapshotInfo(context.Background(), "snap-gone", false)
			if !errors.Is(err, ErrSnapshotNotFound) {
				t.Fatalf("GetSnapshotInfo(%s) error = %v, want ErrSnapshotNotFound", status, err)
			}
		})
	}
}

func TestGetSnapshotRestoreSourceRejectsTombstone(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})

	_, err := GetSnapshotRestoreSource(context.Background(), "snap-gone")
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("GetSnapshotRestoreSource error = %v, want ErrSnapshotNotFound", err)
	}
}

func TestRollbackSandboxToSnapshotRejectsTombstone(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted, OriginSandboxID: "sb-1"}, nil
	})

	_, err := RollbackSandboxToSnapshot(context.Background(), "req-rb", "sb-1", "snap-gone", "cubebox", "")
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("RollbackSandboxToSnapshot error = %v, want ErrSnapshotNotFound", err)
	}
}

func TestRollbackSandboxToSnapshotRejectsExpired(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	past := time.Now().Add(-time.Minute)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady, OriginSandboxID: "sb-1", ExpiresAt: &past}, nil
	})

	_, err := RollbackSandboxToSnapshot(context.Background(), "req-rb", "sb-1", "snap-expired", "cubebox", "")
	if !errors.Is(err, ErrSnapshotExpired) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("RollbackSandboxToSnapshot error = %v, want expired ErrSnapshotExpired", err)
	}
}

func TestEnsureSnapshotReadyForNewUseRejectsTombstone(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})

	err := EnsureSnapshotReadyForNewUse(context.Background(), "snap-gone")
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("EnsureSnapshotReadyForNewUse error = %v, want ErrSnapshotNotFound", err)
	}
}

func TestEnsureSnapshotReadyForNewUseEnforcesTTL(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	expired := time.Now().Add(-time.Minute)
	unexpired := time.Now().Add(time.Hour)
	var rec *models.SnapshotRecord
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(context.Context, string) (*models.SnapshotRecord, error) {
		return rec, nil
	})

	cases := []struct {
		name    string
		rec     *models.SnapshotRecord
		wantErr string // "" means the call must succeed
	}{
		{"ready unexpired passes", &models.SnapshotRecord{SnapshotID: "snap-live", Status: StatusReady, ExpiresAt: &unexpired}, ""},
		{"ready expired rejected", &models.SnapshotRecord{SnapshotID: "snap-expired", Status: StatusReady, ExpiresAt: &expired}, "expired"},
		{"nil expiry passes", &models.SnapshotRecord{SnapshotID: "snap-forever", Status: StatusReady}, ""},
		{"failed status takes precedence", &models.SnapshotRecord{SnapshotID: "snap-failed", Status: StatusFailed, ExpiresAt: &expired}, "status FAILED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec = tc.rec
			err := EnsureSnapshotReadyForNewUse(context.Background(), tc.rec.SnapshotID)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("EnsureSnapshotReadyForNewUse: %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("EnsureSnapshotReadyForNewUse error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestRegisterSnapshotRuntimeRefAllowsTombstoneAcquire(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})
	origAcquire := acquireSnapshotRuntimeRefFn
	t.Cleanup(func() { acquireSnapshotRuntimeRefFn = origAcquire })
	acquired := false
	acquireSnapshotRuntimeRefFn = func(ctx context.Context, ref SnapshotRuntimeRefInfo) error {
		acquired = true
		if ref.SnapshotID != "snap-tomb" || ref.SandboxID != "sb-1" {
			t.Fatalf("unexpected acquire %#v", ref)
		}
		return nil
	}
	patches.ApplyFunc(getSnapshotReadyReplica, func(ctx context.Context, snapshotID, preferredNodeID string) (ReplicaStatus, error) {
		t.Fatal("tombstoned register must skip ready-replica check")
		return ReplicaStatus{}, nil
	})

	if err := RegisterSnapshotRuntimeRefForCreatedSandbox(context.Background(), "snap-tomb", "sb-1", "node-a", "10.0.0.1"); err != nil {
		t.Fatalf("RegisterSnapshotRuntimeRefForCreatedSandbox: %v", err)
	}
	if !acquired {
		t.Fatal("expected acquire on tombstoned snapshot")
	}
}

func TestRegisterSnapshotRuntimeRefAllowsDeletingAcquire(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleting}, nil
	})
	origAcquire := acquireSnapshotRuntimeRefFn
	t.Cleanup(func() { acquireSnapshotRuntimeRefFn = origAcquire })
	acquired := false
	acquireSnapshotRuntimeRefFn = func(ctx context.Context, ref SnapshotRuntimeRefInfo) error {
		acquired = true
		return nil
	}
	patches.ApplyFunc(getSnapshotReadyReplica, func(ctx context.Context, snapshotID, preferredNodeID string) (ReplicaStatus, error) {
		t.Fatal("DELETING register must skip ready-replica check")
		return ReplicaStatus{}, nil
	})

	if err := RegisterSnapshotRuntimeRefForCreatedSandbox(context.Background(), "snap-dying", "sb-1", "node-a", "10.0.0.1"); err != nil {
		t.Fatalf("RegisterSnapshotRuntimeRefForCreatedSandbox: %v", err)
	}
	if !acquired {
		t.Fatal("expected acquire on DELETING snapshot")
	}
}

func TestRegisterSnapshotRuntimeRefReadyStillValidates(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady}, nil
	})
	origAcquire := acquireSnapshotRuntimeRefFn
	t.Cleanup(func() { acquireSnapshotRuntimeRefFn = origAcquire })
	acquireSnapshotRuntimeRefFn = func(ctx context.Context, ref SnapshotRuntimeRefInfo) error {
		t.Fatal("READY register must not acquire after validate fails")
		return nil
	}
	patches.ApplyFunc(getSnapshotReadyReplica, func(ctx context.Context, snapshotID, preferredNodeID string) (ReplicaStatus, error) {
		return ReplicaStatus{}, errors.New("no ready replica")
	})

	err := RegisterSnapshotRuntimeRefForCreatedSandbox(context.Background(), "snap-ready", "sb-1", "node-a", "10.0.0.1")
	if err == nil {
		t.Fatal("READY register must run validate")
	}
}

func TestRegisterSnapshotRuntimeRefWithForeignReadyReplicaProtectsGlobalSnapshot(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady}, nil
	})
	origAcquire := acquireSnapshotRuntimeRefFn
	t.Cleanup(func() { acquireSnapshotRuntimeRefFn = origAcquire })
	var acquired SnapshotRuntimeRefInfo
	acquireSnapshotRuntimeRefFn = func(ctx context.Context, ref SnapshotRuntimeRefInfo) error {
		acquired = ref
		return nil
	}

	err := RegisterSnapshotRuntimeRefForCreatedSandboxWithReplica(
		context.Background(),
		"snap-global",
		"sb-cross",
		"node-target",
		"10.0.0.2",
		ReplicaStatus{NodeID: "node-origin", NodeIP: "10.0.0.1", Status: StatusReady},
	)
	if err != nil {
		t.Fatalf("RegisterSnapshotRuntimeRefForCreatedSandboxWithReplica: %v", err)
	}
	if acquired.SnapshotID != "snap-global" || acquired.SandboxID != "sb-cross" {
		t.Fatalf("acquired ref = %+v, want global snapshot binding", acquired)
	}
	if acquired.NodeID != "node-target" {
		t.Fatalf("acquired node = %q, want target node", acquired.NodeID)
	}
}

func TestConcurrentSnapshotRefRegistrationsDoNotBlockEachOther(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(context.Context, string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: "snap-parallel", Status: StatusReady}, nil
	})
	origAcquire := acquireSnapshotRuntimeRefFn
	defer func() { acquireSnapshotRuntimeRefFn = origAcquire }()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	acquireSnapshotRuntimeRefFn = func(context.Context, SnapshotRuntimeRefInfo) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	replica := ReplicaStatus{NodeID: "node-a", Status: ReplicaStatusReady}
	done := make(chan error, 2)
	for _, sandboxID := range []string{"sb-1", "sb-2"} {
		go func(id string) {
			done <- RegisterSnapshotRuntimeRefForCreatedSandboxWithReplica(
				context.Background(), "snap-parallel", id, "node-a", "", replica)
		}(sandboxID)
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("registrations for different sandboxes serialized on one snapshot")
		}
	}
	deleteStarted := make(chan struct{})
	deleteEntered := make(chan struct{})
	go func() {
		close(deleteStarted)
		_ = withTemplateWriteLock(snapshotResourceLockKey("snap-parallel"), func() error {
			close(deleteEntered)
			return nil
		})
	}()
	<-deleteStarted
	select {
	case <-deleteEntered:
		t.Fatal("snapshot delete entered while registrations held the shared lock")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	released = true
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-deleteEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot delete remained blocked after registrations finished")
	}
}

func TestFailSnapshotDeleteJobReturnsTombstone(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	origTx := withStoreTx
	t.Cleanup(func() { withStoreTx = origTx })
	withStoreTx = func(ctx context.Context, fn func(*gorm.DB) error) error {
		return fn(store.db)
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var status string
	patches.ApplyFunc(updateSnapshotFieldsTx, func(tx *gorm.DB, snapshotID string, values map[string]any) error {
		if s, ok := values["status"].(string); ok {
			status = s
		}
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJobTx, func(tx *gorm.DB, jobID string, values map[string]any) error {
		return nil
	})

	if err := failSnapshotDeleteJob(context.Background(), "job-1", "snap-1", errors.New("cubelet busy")); err != nil {
		t.Fatalf("failSnapshotDeleteJob: %v", err)
	}
	if status != StatusDeleted {
		t.Fatalf("status = %q, want %q", status, StatusDeleted)
	}
}

func TestFailSnapshotDeleteJobRollsBackWhenJobUpdateFails(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	origTx := withStoreTx
	t.Cleanup(func() { withStoreTx = origTx })
	snapWritten := false
	withStoreTx = func(ctx context.Context, fn func(*gorm.DB) error) error {
		if err := fn(store.db); err != nil {
			snapWritten = false
			return err
		}
		return nil
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(updateSnapshotFieldsTx, func(tx *gorm.DB, snapshotID string, values map[string]any) error {
		snapWritten = true
		return nil
	})
	patches.ApplyFunc(updateTemplateImageJobTx, func(tx *gorm.DB, jobID string, values map[string]any) error {
		return errors.New("job write failed")
	})

	err := failSnapshotDeleteJob(context.Background(), "job-1", "snap-1", errors.New("cubelet busy"))
	if err == nil {
		t.Fatal("expected failSnapshotDeleteJob to return the job write error")
	}
	if snapWritten {
		t.Fatal("snapshot row must not stay DELETED when the job update fails")
	}
}

func TestBeginTombstonePhysicalCleanupRequiresZeroRefs(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(ctx context.Context, snapshotID string) (int64, error) {
		return 1, nil
	}
	patches.ApplyFunc(nextSnapshotAttempt, func(ctx context.Context, snapshotID string) (int32, string, error) {
		t.Fatal("must not start delete job while refs remain")
		return 0, "", nil
	})

	jobID, err := beginTombstonePhysicalCleanup(context.Background(), "snap-1")
	if err != nil {
		t.Fatalf("beginTombstonePhysicalCleanup: %v", err)
	}
	if jobID != "" {
		t.Fatalf("jobID = %q, want empty while refs remain", jobID)
	}
}

func TestExpireOrphanSnapshotRuntimeRefsRequiresMissingSandboxAndTTL(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	origExists := sandboxExistsOnMasterFn
	origNow := snapshotNow
	t.Cleanup(func() {
		sandboxExistsOnMasterFn = origExists
		snapshotNow = origNow
	})

	seen := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	snapshotNow = func() time.Time { return seen.Add(snapshotOrphanRuntimeRefTTL + time.Hour) }

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(listSnapshotRecordsByStatus, func(ctx context.Context, statuses ...string) ([]models.SnapshotRecord, error) {
		return []models.SnapshotRecord{{SnapshotID: "snap-1", Status: StatusDeleted}}, nil
	})
	patches.ApplyFunc(ListActiveSnapshotRuntimeRefs, func(ctx context.Context, snapshotID string) ([]SnapshotRuntimeRefInfo, error) {
		return []SnapshotRuntimeRefInfo{{
			SnapshotID: snapshotID,
			SandboxID:  "sb-missing",
			LastSeenAt: &seen,
		}}, nil
	})

	sandboxExistsOnMasterFn = func(ctx context.Context, sandboxID string) bool { return true }
	detached := false
	patches.ApplyFunc(DetachSnapshotRuntimeBinding, func(ctx context.Context, sandboxID, bindingType, reason string) error {
		detached = true
		return nil
	})
	if err := expireOrphanSnapshotRuntimeRefs(context.Background()); err != nil {
		t.Fatalf("expire while sandbox exists: %v", err)
	}
	if detached {
		t.Fatal("must not expire refs while the sandbox still exists on master")
	}

	sandboxExistsOnMasterFn = func(ctx context.Context, sandboxID string) bool { return false }
	snapshotNow = func() time.Time { return seen.Add(time.Hour) }
	if err := expireOrphanSnapshotRuntimeRefs(context.Background()); err != nil {
		t.Fatalf("expire before TTL: %v", err)
	}
	if detached {
		t.Fatal("must not expire refs before last_seen TTL")
	}

	snapshotNow = func() time.Time { return seen.Add(snapshotOrphanRuntimeRefTTL + time.Hour) }
	if err := expireOrphanSnapshotRuntimeRefs(context.Background()); err != nil {
		t.Fatalf("expire after TTL: %v", err)
	}
	if !detached {
		t.Fatal("expected orphan ref detach after TTL when sandbox is gone")
	}
}

func TestGetTemplateKindSkipsTombstone(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getCachedTemplateKind, func(templateID string) (string, bool) {
		return "", false
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})
	patches.ApplyFunc(GetDefinition, func(ctx context.Context, templateID string) (*models.TemplateDefinition, error) {
		return nil, ErrTemplateNotFound
	})

	_, err := GetTemplateKind(context.Background(), "snap-gone")
	if err == nil {
		t.Fatal("GetTemplateKind should not treat a tombstoned snapshot as a live snapshot")
	}
	if !errors.Is(err, ErrTemplateNotFound) && !strings.Contains(err.Error(), "not found") {
		t.Fatalf("GetTemplateKind error = %v, want not found", err)
	}
}

func TestSnapshotRuntimeRefFromTemplateIDIncludesTombstone(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})

	ref, ok := snapshotRuntimeRefFromTemplateID(context.Background(), &sandboxtypes.SandboxBriefData{
		SandboxID:  "sb-1",
		TemplateID: "snap-tomb",
		HostID:     "node-a",
		HostIP:     "10.0.0.1",
	})
	if !ok {
		t.Fatal("tombstoned snapshot row must still be observed from TemplateID")
	}
	if ref.SnapshotID != "snap-tomb" || ref.SandboxID != "sb-1" {
		t.Fatalf("ref = %+v", ref)
	}
}

func TestRetainUnobservedRuntimeRef(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	origExists := sandboxExistsOnMasterFn
	t.Cleanup(func() { sandboxExistsOnMasterFn = origExists })

	item := models.SnapshotRuntimeActive{SnapshotID: "snap-1", SandboxID: "sb-1", BindingType: SnapshotRuntimeBindingMemoryBacking}
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	status := StatusDeleted
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: status}, nil
	})

	sandboxExistsOnMasterFn = func(ctx context.Context, sandboxID string) bool { return true }
	if !retainUnobservedRuntimeRef(context.Background(), item) {
		t.Fatal("tombstone + sandbox on master must keep the unobserved ref")
	}

	status = StatusDeleting
	if !retainUnobservedRuntimeRef(context.Background(), item) {
		t.Fatal("DELETING + sandbox on master must keep the unobserved ref")
	}

	sandboxExistsOnMasterFn = func(ctx context.Context, sandboxID string) bool { return false }
	if retainUnobservedRuntimeRef(context.Background(), item) {
		t.Fatal("tombstone + sandbox gone must still allow detach")
	}

	status = StatusReady
	sandboxExistsOnMasterFn = func(ctx context.Context, sandboxID string) bool { return true }
	if !retainUnobservedRuntimeRef(context.Background(), item) {
		t.Fatal("missing inventory before DELETE must not drop a live rollback binding")
	}
	item.BindingType = SnapshotRuntimeBindingCreatePending
	if retainUnobservedRuntimeRef(context.Background(), item) {
		t.Fatal("an unobserved READY create reservation must still expire after its grace period")
	}
}

func TestSandboxExistsOnMasterFailClosedOnSpecError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetSandboxCache, func(sandboxID string) *localcache.SandboxCache {
		return nil
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(ctx context.Context, sandboxID string) (*types.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool {
		return true
	})
	patches.ApplyFunc(sandboxspec.Get, func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return nil, errors.New("spec db unavailable")
	})

	if !sandboxExistsOnMaster(context.Background(), "sb-spec-err") {
		t.Fatal("spec store error must fail closed and treat the sandbox as still present")
	}
}

func TestSandboxExistsOnMasterIgnoresTombstone(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(ctx context.Context, sandboxID string) (*types.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool {
		return true
	})
	patches.ApplyFunc(sandboxspec.Get, func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return nil, sandboxspec.ErrSandboxSpecNotFound
	})

	const id = "sb-tomb"
	localcache.DeleteSandboxCache(id)
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })

	localcache.TombstoneSandboxCache(id)
	if sandboxExistsOnMaster(context.Background(), id) {
		t.Fatal("tombstoned sandbox without a spec must count as gone")
	}

	localcache.SetSandboxCache(id, &localcache.SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	if !sandboxExistsOnMaster(context.Background(), id) {
		t.Fatal("a live cache entry must count as present")
	}

	localcache.TombstoneSandboxCache(id)
	patches.ApplyFunc(sandboxspec.Get, func(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{}, nil
	})
	if !sandboxExistsOnMaster(context.Background(), id) {
		t.Fatal("a tombstone with a live spec must still count as present")
	}
}

func TestGetTemplateInfoHidesTombstoneDespiteDefinition(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(GetDefinition, func(ctx context.Context, templateID string) (*models.TemplateDefinition, error) {
		return &models.TemplateDefinition{TemplateID: templateID, Kind: TemplateKindSnapshot, Status: StatusReady}, nil
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})
	patches.ApplyFunc(ListReplicas, func(ctx context.Context, templateID string) ([]models.TemplateReplica, error) {
		t.Fatal("must not list replicas for a tombstoned snapshot")
		return nil, nil
	})

	_, err := GetTemplateInfo(context.Background(), "snap-gone")
	if !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("GetTemplateInfo error = %v, want ErrTemplateNotFound", err)
	}
}

func TestListTemplatesHidesTombstonedDefinition(t *testing.T) {
	oldDB := store.db
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(hiddenSnapshotIDs, func(ctx context.Context) (map[string]struct{}, error) {
		return map[string]struct{}{"snap-tomb": {}}, nil
	})

	store.db = stubListTemplatesDB(t,
		[]models.TemplateDefinition{
			{TemplateID: "snap-tomb", Kind: TemplateKindSnapshot, Status: StatusReady},
			{TemplateID: "tpl-live", Status: StatusReady},
		},
		nil,
	)

	out, listErr := ListTemplates(context.Background())
	if listErr != nil {
		t.Fatalf("ListTemplates: %v", listErr)
	}
	ids := make([]string, 0, len(out))
	foundLive := false
	for _, item := range out {
		ids = append(ids, item.TemplateID)
		if item.TemplateID == "snap-tomb" {
			t.Fatalf("tombstoned definition leaked into ListTemplates: %v", ids)
		}
		if item.TemplateID == "tpl-live" {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatalf("live template missing from ListTemplates: %v", ids)
	}
}

func TestGetTemplateInfoHidesTombstoneDespiteCreateJob(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(GetDefinition, func(ctx context.Context, templateID string) (*models.TemplateDefinition, error) {
		return nil, ErrTemplateNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})
	patches.ApplyFunc(getLatestTemplateImageJobByTemplateID, func(ctx context.Context, templateID string) (*models.TemplateImageJob, error) {
		t.Fatal("job fallback must not resurrect a tombstoned snapshot")
		return &models.TemplateImageJob{TemplateID: templateID, Status: JobStatusReady}, nil
	})

	_, err := GetTemplateInfo(context.Background(), "snap-gone")
	if !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("GetTemplateInfo error = %v, want ErrTemplateNotFound", err)
	}
}

func TestGetTemplateRequestRejectsTombstone(t *testing.T) {
	invalidateTemplateCaches("snap-gone-req")
	defer invalidateTemplateCaches("snap-gone-req")

	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted, RequestJSON: `{}`}, nil
	})

	_, err := GetTemplateRequest(context.Background(), "snap-gone-req")
	if !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("GetTemplateRequest error = %v, want ErrTemplateNotFound", err)
	}
}

func TestHiddenSnapshotIDsIncludesDeletedAndDeleting(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(listSnapshotRecordsByStatus, func(ctx context.Context, statuses ...string) ([]models.SnapshotRecord, error) {
		if len(statuses) != 2 || statuses[0] != StatusDeleted || statuses[1] != StatusDeleting {
			t.Fatalf("statuses = %v, want DELETED, DELETING", statuses)
		}
		return []models.SnapshotRecord{
			{SnapshotID: "snap-tomb", Status: StatusDeleted},
			{SnapshotID: "snap-dying", Status: StatusDeleting},
		}, nil
	})

	ids, err := hiddenSnapshotIDs(context.Background())
	if err != nil {
		t.Fatalf("hiddenSnapshotIDs: %v", err)
	}
	if _, ok := ids["snap-tomb"]; !ok {
		t.Fatal("missing snap-tomb")
	}
	if _, ok := ids["snap-dying"]; !ok {
		t.Fatal("missing snap-dying")
	}
	if _, ok := ids["snap-ready"]; ok {
		t.Fatal("READY snapshot must not be hidden from job fallback")
	}
}

func stubListTemplatesDB(t *testing.T, defs []models.TemplateDefinition, jobs []models.TemplateImageJob) *gorm.DB {
	t.Helper()
	sqlDB, err := sql.Open("mysql", "root:root@tcp(127.0.0.1:3306)/unused?parseTime=true")
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(gormmysql.New(gormmysql.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Query().Replace("gorm:query", func(tx *gorm.DB) {
		switch dest := tx.Statement.Dest.(type) {
		case *[]models.TemplateDefinition:
			*dest = append([]models.TemplateDefinition(nil), defs...)
		case *[]models.TemplateImageJob:
			*dest = append([]models.TemplateImageJob(nil), jobs...)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestRollbackSandboxToSnapshotRejectsFilesystemOnlyTarget(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{
			SnapshotID:      snapshotID,
			Status:          StatusReady,
			OriginSandboxID: "sb-1",
			Mode:            "fs-only",
		}, nil
	})

	_, err := RollbackSandboxToSnapshot(context.Background(), "req-rb", "sb-1", "snap-fs", "cubebox", "")
	if !errors.Is(err, ErrFilesystemOnlyRollback) {
		t.Fatalf("RollbackSandboxToSnapshot error = %v, want ErrFilesystemOnlyRollback", err)
	}
}

func TestRollbackSandboxToSnapshotAcceptsLegacyEmptyMode(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getTemplateImageJobByRequestID, func(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
		return nil, gorm.ErrRecordNotFound
	})
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		// Rows created before the mode column exist are always full.
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady, OriginSandboxID: "sb-1"}, nil
	})
	patches.ApplyFunc(getSandboxData, func(ctx context.Context, sandboxID, instanceType string) (*sandboxtypes.SandboxData, error) {
		return nil, errors.New("stop after mode check")
	})

	_, err := RollbackSandboxToSnapshot(context.Background(), "req-rb", "sb-1", "snap-legacy", "cubebox", "")
	if errors.Is(err, ErrFilesystemOnlyRollback) {
		t.Fatalf("legacy empty mode must be treated as full, got %v", err)
	}
}

func TestAttachSnapshotRuntimeBindingFinalizesReplacedTombstone(t *testing.T) {
	db := snapshotReservationTestDB(t)
	ctx := context.Background()

	if err := db.Create(&models.SnapshotRecord{SnapshotID: "snap-old", Status: StatusDeleted}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.SnapshotRecord{SnapshotID: "snap-new", Status: StatusReady}).Error; err != nil {
		t.Fatal(err)
	}

	var finalized []string
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(maybeFinalizeTombstone, func(_ context.Context, snapshotID string) {
		finalized = append(finalized, snapshotID)
	})

	if err := AttachSnapshotRuntimeBinding(ctx, SnapshotRuntimeRefInfo{
		SnapshotID: "snap-old",
		SandboxID:  "sb-rb-1",
		NodeID:     "node-a",
		NodeIP:     "10.0.0.1",
	}, "created"); err != nil {
		t.Fatalf("initial attach failed: %v", err)
	}
	if len(finalized) != 0 {
		t.Fatalf("initial attach must not finalize anything, got %v", finalized)
	}

	if err := AttachSnapshotRuntimeBinding(ctx, SnapshotRuntimeRefInfo{
		SnapshotID: "snap-new",
		SandboxID:  "sb-rb-1",
		NodeID:     "node-a",
		NodeIP:     "10.0.0.1",
	}, "rollback"); err != nil {
		t.Fatalf("rollback attach failed: %v", err)
	}
	if len(finalized) != 1 || finalized[0] != "snap-old" {
		t.Fatalf("finalized = %v, want [snap-old]", finalized)
	}
}
