// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	ec "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestBuildCompletionEventsOnlyAfterReadyWrite pins the boundary the completion
// helper claims: it announces build.completed only for a row that actually
// reached READY. finishTemplateImageJobAfterArtifact records a failed terminal
// write on its span instead of returning it, so a caller that saw no error can
// still be holding a RUNNING row.
func TestBuildCompletionEventsOnlyAfterReadyWrite(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-1", TemplateID: "tpl-1", SourceImageRef: "registry/img:1",
		InstanceType: "SA2", Operation: JobOperationRedo,
		Status: JobStatusRunning, ReadyNodeCount: 3,
	}).Error)

	p, err := webhook.NewBufferedPublisher(8)
	require.NoError(t, err)
	SetWebhookPublisher(p)
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	publishTemplateBuildCompletionForJob(context.Background(), "job-1", "art-1")
	require.Equal(t, 0, len(p.Events()), "must not announce completion from a non-READY row")

	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job-1").
		Update("status", JobStatusReady).Error)

	publishTemplateBuildCompletionForJob(context.Background(), "job-1", "art-1")
	require.Equal(t, 2, len(p.Events()),
		"a READY redo publishes build.completed and migrated")
}

// TestBuildStartedCarriesRowBuildMode decodes the delivered payload: started,
// completed and failed all read build_mode off the row, so a redo reports
// redo:<instance> rather than the hard-coded "remote", and the build id travels
// in sandbox_build_id for correlation.
func TestBuildStartedCarriesRowBuildMode(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-2", TemplateID: "tpl-2", SourceImageRef: "registry/img:2",
		InstanceType: "SA2", Operation: JobOperationRedo, Status: JobStatusPending,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishTemplateBuildStartedForJob(context.Background(), "job-2")

	select {
	case body := <-bodies:
		var payload struct {
			BuildID   string         `json:"sandbox_build_id"`
			EventData map[string]any `json:"event_data"`
		}
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "job-2", payload.BuildID)
		require.Equal(t, "redo:SA2", payload.EventData["build_mode"])
		require.Equal(t, "SA2", payload.EventData["instance_type"])
	case <-time.After(20 * time.Second):
		t.Fatal("build.started was not delivered")
	}
}

// awaitEvents collects delivered bodies until every wanted event type has
// arrived. The two events of one build can be delivered by different workers, so
// a helper that returns on the first match would drop the other one and then
// wait for an event that is already gone.
// hookMu serializes tests that install a process-global webhook publisher
// while other tests in the package may run in parallel.
var hookMu sync.Mutex

func awaitEvents(t *testing.T, bodies <-chan []byte, want ...string) map[string]map[string]any {
	t.Helper()
	got := make(map[string]map[string]any, len(want))
	deadline := time.After(20 * time.Second)
	for len(got) < len(want) {
		select {
		case raw := <-bodies:
			var payload map[string]any
			require.NoError(t, json.Unmarshal(raw, &payload))
			eventType, _ := payload["type"].(string)
			for _, expected := range want {
				if eventType == expected {
					got[expected] = payload
				}
			}
		case <-deadline:
			t.Fatalf("delivered %d of %d expected events: %v", len(got), len(want), got)
		}
	}
	return got
}

// TestSnapshotDeletedCarriesNoError pins the payload contract of the delete
// event: it fires only when the delete job committed, so there is no error to
// carry. The producer used to take instance_type/error_message parameters that
// every caller filled with empty strings, which is how the field table ended up
// promising a field that could never exist.
func TestSnapshotDeletedCarriesNoError(t *testing.T) {
	r, bodies := webhooktest.Runtime(t, webhook.TypeSnapshotDeleted)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishSnapshotDeleted(context.Background(), "snap-1")

	payload := awaitEvents(t, bodies, webhook.TypeSnapshotDeleted)[webhook.TypeSnapshotDeleted]
	require.Equal(t, "snap-1", payload["snapshot_id"])
	data, _ := payload["event_data"].(map[string]any)
	require.NotContains(t, data, "error_message")
}

// TestRedoFailurePairsWithItsOwnStart covers the pair that the redistribution
// redo could not produce before: it runs in-process instead of being forwarded,
// so it announces its own build.started and every persisted FAILED on it closes
// that start with build.failed. The announcement is recorded on the row, so the
// resumed path cannot announce the same start twice.
func TestRedoFailurePairsWithItsOwnStart(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-redo", TemplateID: "tpl-redo", SourceImageRef: "registry/img:3",
		InstanceType: "SA2", Operation: JobOperationRedo,
		Status: JobStatusRunning, Phase: JobPhaseDistributing,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishTemplateBuildStartedForJob(context.Background(), "job-redo")
	PublishTemplateBuildStartedForJob(context.Background(), "job-redo")
	failRedoTemplateImageJob(context.Background(), "job-redo", JobPhaseDistributing,
		"artifact redistribution failed on all 2 nodes")

	events := awaitEvents(t, bodies, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)

	startedData, _ := events[webhook.TypeTemplateBuildStarted]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", startedData["build_mode"])

	failedData, _ := events[webhook.TypeTemplateBuildFailed]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", failedData["build_mode"])
	require.Equal(t, "artifact redistribution failed on all 2 nodes", failedData["error_message"])

	// Still one start for this build after it failed: the row is the record, so
	// a late report cannot open a second pair.
	PublishTemplateBuildStartedForJob(context.Background(), "job-redo")
	select {
	case raw := <-bodies:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(raw, &payload))
		t.Fatalf("unexpected duplicate event %v", payload["type"])
	case <-time.After(300 * time.Millisecond):
	}

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-redo").First(&row).Error)
	require.True(t, row.AnnouncedStarted)
	require.Equal(t, JobStatusFailed, row.Status)
}

// TestFailTemplateImageJobLeavesAFinishedRowAlone pins the guard on the shared
// failure writer. Widening its reach to every redo path widened the window in
// which the job can reach READY between the decision to fail it and the write,
// so a finished row must keep its state and announce nothing — while a missing
// row stays an error, because that is not a lost race.
func TestFailTemplateImageJobLeavesAFinishedRowAlone(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-ready", TemplateID: "tpl-ready", Operation: JobOperationRedo,
		Status: JobStatusReady,
	}).Error)

	p, err := webhook.NewBufferedPublisher(4)
	require.NoError(t, err)
	SetWebhookPublisher(p)
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	transitioned, err := failTemplateImageJob(context.Background(), "job-ready", map[string]any{
		"error_message": "late failure",
	})
	require.NoError(t, err)
	require.False(t, transitioned)
	require.Empty(t, p.Events(), "a finished job has no failure to announce")

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-ready").First(&row).Error)
	require.Equal(t, JobStatusReady, row.Status)
	require.Empty(t, row.ErrorMessage)

	// BUILT is not terminal: failing a job stuck there is exactly what the
	// reconciler does when a build cannot be replayed, so a guard that only
	// accepted PENDING/RUNNING would leave those jobs stuck forever.
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-built", TemplateID: "tpl-built", Operation: JobOperationCreate,
		Status: JobStatusBuilt, AnnouncedStarted: true,
	}).Error)
	transitioned, err = failTemplateImageJob(context.Background(), "job-built", map[string]any{
		"error_message": "cannot be replayed",
	})
	require.NoError(t, err)
	require.True(t, transitioned)
	var built models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-built").First(&built).Error)
	require.Equal(t, JobStatusFailed, built.Status)

	_, err = failTemplateImageJob(context.Background(), "job-that-does-not-exist", map[string]any{})
	require.Error(t, err)
}

// TestRedoJobAnnouncesItsStartOnTheRealPath drives runRedoTemplateImageJob, the
// function that actually runs a redistribution-only redo, instead of the
// producers — so deleting the announcement from the run fails this test. The run
// is made to fail at its first real step (decoding the persisted request), which
// is already past the announcement, and both event types are required: a start
// with no failure after it and a failure with no start before it each fail here.
func TestRedoJobAnnouncesItsStartOnTheRealPath(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-run-redo", TemplateID: "tpl-run-redo", SourceImageRef: "registry/img:5",
		InstanceType: "SA2", Operation: JobOperationRedo, Status: JobStatusPending,
		// Not a request JSON: the run fails immediately after announcing.
		RequestJSON: "not-a-request",
	}).Error)

	// The definition lookup happens before the job row is even read; make it
	// report "not a committed template" so the run reaches the job and fails at
	// the request decode instead.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) {
		return nil, ErrTemplateNotFound
	})

	// Other tests in this package switch the publisher while running in
	// parallel; hold the publisher slot for the duration of this run so the
	// async checks below observe only this test's events.
	hookMu.Lock()
	defer hookMu.Unlock()

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	runRedoTemplateImageJob(context.Background(), "job-run-redo",
		&types.RedoTemplateFromImageReq{TemplateID: "tpl-run-redo"}, "")

	events := awaitEvents(t, bodies, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)

	startedData, _ := events[webhook.TypeTemplateBuildStarted]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", startedData["build_mode"])

	failedData, _ := events[webhook.TypeTemplateBuildFailed]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", failedData["build_mode"])
	require.NotEmpty(t, failedData["error_message"])

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-run-redo").First(&row).Error)
	require.Equal(t, JobStatusFailed, row.Status)
	require.True(t, row.AnnouncedStarted)
}

// TestRedoSuccessPublishesBuildCompletedAndMigrated drives runRedoTemplateImageJob
// through its real in-process redistribution to READY. The regression this pins:
// the local redo used to publish only migrated on success, so a subscriber that
// closes build.started with completed/failed never saw it end.
func TestRedoSuccessPublishesBuildCompletedAndMigrated(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-redo-ready", TemplateID: "tpl-redo-ready", SourceImageRef: "registry/img:4",
		InstanceType: "SA2", Operation: JobOperationRedo, Status: JobStatusPending,
		ResumePhase: JobPhaseDistributing, ArtifactID: "art-redo-ready",
		RequestJSON: `{"request_id":"req-1","template_id":"tpl-redo-ready","instance_type":"SA2","source_image_ref":"registry/img:4"}`,
	}).Error)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) {
		return nil, ErrTemplateNotFound
	})
	patches.ApplyFunc(unmarshalTemplateImageJobRequest, func(string) (*types.CreateTemplateFromImageReq, error) {
		return &types.CreateTemplateFromImageReq{
			Request:        &types.Request{RequestID: "req-1"},
			TemplateID:     "tpl-redo-ready",
			InstanceType:   "SA2",
			SourceImageRef: "registry/img:4",
			Backend:        "xfs",
		}, nil
	})
	patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
		return []models.TemplateReplica{{NodeID: "node-a", Status: ReplicaStatusFailed}}, nil
	})
	patches.ApplyFunc(resolveRedoTargets, func(string, *types.RedoTemplateFromImageReq, []models.TemplateReplica) ([]*node.Node, error) {
		return []*node.Node{{InsID: "node-a", IP: "10.0.0.1", Healthy: true}}, nil
	})
	patches.ApplyFunc(rootfsArtifactReusableForRedo, func(context.Context, string) bool { return true })
	patches.ApplyFunc(getRootfsArtifactByID, func(_ context.Context, _ string) (*models.RootfsArtifact, error) {
		return &models.RootfsArtifact{ArtifactID: "art-redo-ready", Status: ArtifactStatusReady, GeneratedRequestJSON: "{}", ImageConfigJSON: "{}", Ext4Path: "/tmp/art.ext4"}, nil
	})
	patches.ApplyFunc(validateReusableRootfsArtifactFile, func(*models.RootfsArtifact) error { return nil })
	patches.ApplyFunc(generateTemplateCreateRequest, func(context.Context, *types.CreateTemplateFromImageReq, *models.RootfsArtifact, DockerImageConfig, string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			InstanceType: "SA2",
			Annotations:  map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: "tpl-redo-ready"},
		}, nil
	})
	patches.ApplyFunc(ensureRedoTemplateNotInUse, func(context.Context, string, string, string, bool, []*node.Node) error { return nil })
	patches.ApplyFunc(cleanupRedoArtifactBeforeRedistribute, func(context.Context, string, string, string, []*node.Node) error { return nil })
	patches.ApplyFunc(distributeRootfsArtifact, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string) ([]*node.Node, int32, int32, int32, error) {
		return []*node.Node{{InsID: "node-a", IP: "10.0.0.1", Healthy: true}}, 1, 1, 0, nil
	})
	patches.ApplyFunc(prepareRedoTemplateReplicas, func(context.Context, string, string, []models.TemplateReplica, []*node.Node, string) error {
		return nil
	})
	patches.ApplyFunc(normalizeStoredTemplateRequest, func(req *types.CreateCubeSandboxReq, _ bool) (*types.CreateCubeSandboxReq, error) {
		if req.Annotations == nil {
			req.Annotations = map[string]string{}
		}
		req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = "tpl-redo-ready"
		return req, nil
	})
	patches.ApplyFunc(ensureTemplateDefinitionWithOptions, func(context.Context, string, *types.CreateCubeSandboxReq, string, string, definitionCreateOptions) (bool, error) {
		return true, nil
	})
	origList := listRedoTemplateSandboxes
	t.Cleanup(func() { listRedoTemplateSandboxes = origList })
	listRedoTemplateSandboxes = func(context.Context, *types.ListCubeSandboxReq) *types.ListCubeSandboxRes {
		return &types.ListCubeSandboxRes{Ret: &types.Ret{RetCode: int(ec.ErrorCode_Success)}}
	}
	patches.ApplyFunc(createTemplateReplicasOnNodes, func(context.Context, string, *types.CreateCubeSandboxReq, []*node.Node, replicaRunOptions) ([]ReplicaStatus, error) {
		return []ReplicaStatus{{NodeID: "node-a", Status: ReplicaStatusReady}}, nil
	})
	patches.ApplyFunc(refreshTemplateReplicaSummary, func(context.Context, string, string) (string, error) { return "", nil })
	patches.ApplyFunc(GetTemplateInfo, func(_ context.Context, templateID string) (*TemplateInfo, error) {
		return &TemplateInfo{TemplateID: templateID, Status: StatusReady}, nil
	})

	hookMu.Lock()
	defer hookMu.Unlock()
	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildCompleted, webhook.TypeTemplateMigrated)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	runRedoTemplateImageJob(context.Background(), "job-redo-ready", &types.RedoTemplateFromImageReq{TemplateID: "tpl-redo-ready"}, "")

	events := awaitEvents(t, bodies, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildCompleted, webhook.TypeTemplateMigrated)
	completedData, _ := events[webhook.TypeTemplateBuildCompleted]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", completedData["build_mode"])
	require.EqualValues(t, 1, completedData["ready_node_count"])
	require.Equal(t, "job-redo-ready", events[webhook.TypeTemplateBuildCompleted]["sandbox_build_id"])

	migratedData, _ := events[webhook.TypeTemplateMigrated]["event_data"].(map[string]any)
	require.Equal(t, "SA2", migratedData["instance_type"])
	require.EqualValues(t, 1, migratedData["ready_node_count"])

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-redo-ready").First(&row).Error)
	require.Equal(t, JobStatusReady, row.Status)
}

// TestDeleteTemplatePublishesDeleted exercises the real delete flow (cleanup
// seams only) and asserts template.lifecycle.deleted carries the instance type
// and template id.
func TestDeleteTemplatePublishesDeleted(t *testing.T) {
	rec := stubDeleteFlow(t, false)
	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateDeleted)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	err := deleteTemplateWithTargets(context.Background(), "tpl-del-webhook", &templateCleanupTargets{
		InstanceType: "SA2",
		ArtifactIDs:  map[string]struct{}{},
		Locators:     []templateCleanupLocator{{NodeID: "node-a", NodeIP: "10.0.0.1"}},
		Jobs:         []models.TemplateImageJob{{TemplateID: "tpl-del-webhook", Status: JobStatusReady}},
	}, DeleteTemplateOptions{})
	require.NoError(t, err)
	require.Len(t, rec.stages, 4)

	payload := awaitEvents(t, bodies, webhook.TypeTemplateDeleted)[webhook.TypeTemplateDeleted]
	require.Equal(t, "tpl-del-webhook", payload["sandbox_template_id"])
	data, _ := payload["event_data"].(map[string]any)
	require.Equal(t, "SA2", data["instance_type"])
}

// TestSnapshotDeleteJobPublishesDeleted drives runSnapshotDeleteJob to its
// committed boundary and asserts template.lifecycle.snapshot.deleted carries the
// snapshot id and no error_message.
func TestSnapshotDeleteJobPublishesDeleted(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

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
	runReplicaCleanup = func(context.Context, string, []templateCleanupLocator, string) error { return nil }
	runMetadataCleanup = func(context.Context, string) error { return nil }
	runTemplateJobCleanup = func(context.Context, string) error { return nil }
	runArtifactCleanup = func(context.Context, string, *templateCleanupTargets) error { return nil }
	runSnapshotReferenceCleanup = func(context.Context, string, *templateCleanupTargets) error { return nil }

	patches.ApplyFunc(updateTemplateImageJob, func(context.Context, string, map[string]any) error { return nil })
	patches.ApplyFunc(discoverTemplateCleanupTargets, func(context.Context, string, string) (*templateCleanupTargets, error) {
		return &templateCleanupTargets{ArtifactIDs: map[string]struct{}{}}, nil
	})
	patches.ApplyFunc(snapshotDeleteLocators, func(*templateCleanupTargets) ([]templateCleanupLocator, error) { return nil, nil })
	patches.ApplyFunc(invalidateTemplateCaches, func(string) {})
	origCount := countActiveSnapshotRuntimeRefsFn
	t.Cleanup(func() { countActiveSnapshotRuntimeRefsFn = origCount })
	countActiveSnapshotRuntimeRefsFn = func(context.Context, string) (int64, error) { return 0, nil }

	r, bodies := webhooktest.Runtime(t, webhook.TypeSnapshotDeleted)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	require.NoError(t, runSnapshotDeleteJob(context.Background(), "job-snap-del", "snap-del-webhook"))

	payload := awaitEvents(t, bodies, webhook.TypeSnapshotDeleted)[webhook.TypeSnapshotDeleted]
	require.Equal(t, "snap-del-webhook", payload["snapshot_id"])
	require.NotContains(t, payload, "event_data")
}

// TestSnapshotRollbackPublishesNewGen drives runSnapshotRollbackJob to success
// and asserts template.lifecycle.snapshot.rollback.completed carries the new
// generation returned by the rollback RPC.
func TestSnapshotRollbackPublishesNewGen(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.RollbackSandbox, func(context.Context, string, *cubebox.RollbackSandboxRequest) (*cubebox.RollbackSandboxResponse, error) {
		return &cubebox.RollbackSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_Success}, NewGen: 7}, nil
	})
	patches.ApplyFunc(AttachSnapshotRuntimeBinding, func(context.Context, SnapshotRuntimeRefInfo, string) error { return nil })
	patches.ApplyFunc(updateTemplateImageJob, func(context.Context, string, map[string]any) error { return nil })
	patches.ApplyFunc(recordSnapshotRollbackResult, func(bool) {})

	r, bodies := webhooktest.Runtime(t, webhook.TypeSnapshotRollback)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	require.NoError(t, runSnapshotRollbackJob(context.Background(), "job-rb", "sb-rb", "snap-rb", "node-1", "10.0.0.1",
		ReplicaStatus{}, 7, 0, "xfs"))

	payload := awaitEvents(t, bodies, webhook.TypeSnapshotRollback)[webhook.TypeSnapshotRollback]
	require.Equal(t, "snap-rb", payload["snapshot_id"])
	require.Equal(t, "sb-rb", payload["sandbox_id"])
	data, _ := payload["event_data"].(map[string]any)
	require.EqualValues(t, 7, data["new_gen"])
}

// TestContinueRemoteBuildPublishesFailedOnce drives ContinueTemplateImageJobAfterRemoteBuild
// through a distribution failure. finishTemplateImageJobAfterArtifact owns the
// failure event, so the wrapper must not publish a second one: exactly one
// build.failed (same id in the store, one delivery) may reach the subscriber.
func TestContinueRemoteBuildPublishesFailedOnce(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-remote-fail", TemplateID: "tpl-remote-fail", SourceImageRef: "registry/img:20",
		InstanceType: "SA2", Operation: JobOperationCreate, Status: JobStatusRunning,
		Phase: JobPhaseDistributing, AnnouncedStarted: true,
	}).Error)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(distributeForBuild, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string, *replicaPipeline) ([]*node.Node, int32, int32, int32, error) {
		return nil, 2, 0, 2, errors.New("all cubelets unreachable")
	})

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	err := ContinueTemplateImageJobAfterRemoteBuild(context.Background(), &RemoteBuildContinuation{
		jobID: "job-remote-fail",
		req: &types.CreateTemplateFromImageReq{
			Request: &types.Request{RequestID: "req-remote-fail"}, TemplateID: "tpl-remote-fail",
			InstanceType: "SA2", SourceImageRef: "registry/img:20",
		},
		artifact:     &models.RootfsArtifact{ArtifactID: "art-remote-fail", Status: ArtifactStatusReady},
		generatedReq: &types.CreateCubeSandboxReq{InstanceType: "SA2"},
	})
	require.Error(t, err)

	raw := awaitEventRaw(t, bodies, webhook.TypeTemplateBuildFailed)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.Equal(t, "job-remote-fail", payload["sandbox_build_id"])
	data, _ := payload["event_data"].(map[string]any)
	require.Contains(t, data["error_message"], "all cubelets unreachable")

	// A second build.failed would carry a fresh event id (and would be a second
	// envelope); neither may appear.
	select {
	case dup := <-bodies:
		t.Fatalf("duplicate build.failed delivered: %s", dup)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestContinueRemoteBuildKeepsBuildDiagnosticsOnFailure pins the diagnosis
// persisted on a failed post-build job: even with no container tails and with
// the status passed separately to the conditional write, buildDiagnostics
// (step / last completed / budget) must land in result_json.
func TestContinueRemoteBuildKeepsBuildDiagnosticsOnFailure(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-remote-diag", TemplateID: "tpl-remote-diag", SourceImageRef: "registry/img:21",
		InstanceType: "SA2", Operation: JobOperationCreate, Status: JobStatusRunning,
		Phase:      JobPhaseDistributing,
		ResultJSON: `{"keep":"me"}`,
	}).Error)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(distributeForBuild, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string, *replicaPipeline) ([]*node.Node, int32, int32, int32, error) {
		return []*node.Node{{InsID: "node-a", IP: "10.0.0.1", Healthy: true}}, 1, 1, 0, nil
	})
	patches.ApplyFunc(normalizeStoredTemplateRequest, func(req *types.CreateCubeSandboxReq, _ bool) (*types.CreateCubeSandboxReq, error) {
		return req, nil
	})
	patches.ApplyFunc(ensureTemplateDefinitionWithOptions, func(context.Context, string, *types.CreateCubeSandboxReq, string, string, definitionCreateOptions) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(createTemplateReplicasOnNodes, func(context.Context, string, *types.CreateCubeSandboxReq, []*node.Node, replicaRunOptions) ([]ReplicaStatus, error) {
		return []ReplicaStatus{{NodeID: "node-a", Status: ReplicaStatusReady}}, nil
	})
	patches.ApplyFunc(finalizeTemplateReplicas, func(context.Context, string, string, string, string, []ReplicaStatus) (*TemplateInfo, string, error) {
		return nil, "", errors.New("replica summary update failed")
	})
	patches.ApplyFunc(cleanupFailedRootfsArtifact, func(context.Context, *models.RootfsArtifact, string, string) error {
		return nil
	})

	err := ContinueTemplateImageJobAfterRemoteBuild(context.Background(), &RemoteBuildContinuation{
		jobID: "job-remote-diag",
		req: &types.CreateTemplateFromImageReq{
			Request: &types.Request{RequestID: "req-remote-diag"}, TemplateID: "tpl-remote-diag",
			InstanceType: "SA2", SourceImageRef: "registry/img:21",
		},
		artifact:     &models.RootfsArtifact{ArtifactID: "art-remote-diag", Status: ArtifactStatusReady},
		generatedReq: &types.CreateCubeSandboxReq{InstanceType: "SA2"},
	})
	require.Error(t, err)

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-remote-diag").First(&row).Error)
	require.Equal(t, JobStatusFailed, row.Status)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(row.ResultJSON), &result))
	require.Equal(t, "me", result["keep"], "unknown fields of the previous result_json must survive")
	diag, ok := result["buildDiagnostics"].(map[string]any)
	require.True(t, ok, "failed post-build job must keep buildDiagnostics: %s", row.ResultJSON)
	require.Equal(t, "FinalizeTemplate", diag["step"])
	require.Equal(t, "distribute", diag["lastCompleted"])
}

// awaitEventRaw returns the first delivered body of the wanted type.
func awaitEventRaw(t *testing.T, bodies <-chan []byte, want string) []byte {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case raw := <-bodies:
			var payload struct {
				Type string `json:"type"`
			}
			require.NoError(t, json.Unmarshal(raw, &payload))
			if payload.Type == want {
				return raw
			}
		case <-deadline:
			t.Fatalf("event %s was not delivered", want)
		}
	}
}

func TestBuildFailedTruncatesOversizedUTF8ErrorMessage(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	oversized := strings.Repeat("错", 1500) // 4500 UTF-8 bytes (> 4096)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-long-err", TemplateID: "tpl-long-err", SourceImageRef: "registry/img:30",
		InstanceType: "SA2", Operation: JobOperationCreate, Status: JobStatusFailed,
		ErrorMessage: oversized,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishTemplateBuildFailedForJob(context.Background(), "job-long-err")

	payload := awaitEvents(t, bodies, webhook.TypeTemplateBuildFailed)[webhook.TypeTemplateBuildFailed]
	data, _ := payload["event_data"].(map[string]any)
	msg, _ := data["error_message"].(string)
	require.NotEmpty(t, msg)
	require.LessOrEqual(t, len(msg), maxWebhookErrorMessageBytes)
	require.True(t, utf8.ValidString(msg))
	require.True(t, strings.HasSuffix(msg, "...(truncated)"))
}

func TestFailRedoAfterReplicasPreservesStepAndFields(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-redo-step", TemplateID: "tpl-redo-step", SourceImageRef: "registry/img:31",
		InstanceType: "SA2", Operation: JobOperationRedo, Status: JobStatusRunning,
		AnnouncedStarted: true,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	replicas := []ReplicaStatus{{
		NodeID:    "node-1",
		Status:    ReplicaStatusFailed,
		buildTail: &buildTail{NodeID: "node-1", Availability: "available", Stderr: []string{"boom"}},
	}}
	failRedoAfterReplicas(context.Background(), "job-redo-step", replicas, "AppSnapshot", "snapshot failed", map[string]any{
		"artifact_id":     "art-redo-step",
		"artifact_status": ArtifactStatusReady,
		"result_json":     `{"status":"FAILED"}`,
	})

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-redo-step").First(&row).Error)
	require.Equal(t, JobStatusFailed, row.Status)
	require.Equal(t, "art-redo-step", row.ArtifactID)
	require.Equal(t, ArtifactStatusReady, row.ArtifactStatus)

	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(row.ResultJSON), &result))
	require.Equal(t, "FAILED", result["status"])
	diag, ok := result["buildDiagnostics"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "AppSnapshot", diag["step"])

	payload := awaitEvents(t, bodies, webhook.TypeTemplateBuildFailed)[webhook.TypeTemplateBuildFailed]
	require.Equal(t, "job-redo-step", payload["sandbox_build_id"])
}

func TestFailActiveTemplateWorkHandlesBuiltAndNonBuildOps(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-del-built", TemplateID: "tpl-del", SourceImageRef: "registry/img:32",
		InstanceType: "SA2", Operation: JobOperationCreate, Status: JobStatusBuilt,
		AnnouncedStarted: true,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-del-commit", TemplateID: "tpl-del",
		InstanceType: "SA2", Operation: JobOperationCommit, Status: JobStatusRunning,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	err := failActiveTemplateWork(context.Background(), "tpl-del", &templateCleanupTargets{
		Jobs: []models.TemplateImageJob{
			{JobID: "job-del-built", Operation: JobOperationCreate, Status: JobStatusBuilt},
			{JobID: "job-del-commit", Operation: JobOperationCommit, Status: JobStatusRunning},
		},
	})
	require.NoError(t, err)

	for _, id := range []string{"job-del-built", "job-del-commit"} {
		var row models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", id).First(&row).Error)
		require.Equal(t, JobStatusFailed, row.Status)
	}

	payload := awaitEvents(t, bodies, webhook.TypeTemplateBuildFailed)[webhook.TypeTemplateBuildFailed]
	require.Equal(t, "job-del-built", payload["sandbox_build_id"])

	select {
	case extra := <-bodies:
		t.Fatalf("non-build COMMIT job must not publish build.failed, got %s", extra)
	case <-time.After(300 * time.Millisecond):
	}
}
