// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	"gorm.io/gorm"
)

// Exercise the real CREATE owner and SQLite publication. Only node discovery,
// RPC boundaries and artifact availability are stubbed.
type pipelineFixture struct {
	req       *types.CreateTemplateFromImageReq
	generated *types.CreateCubeSandboxReq
	job       *models.TemplateImageJob
	artifact  *models.RootfsArtifact
	config    *config.CommonConf
	p         *gomonkey.Patches
}

func setupPipeline(t *testing.T, nodes ...*node.Node) *pipelineFixture {
	t.Helper()
	savedQueue := replicaBackfills
	replicaBackfills = newBackfillQueue(2)
	t.Cleanup(func() { replicaBackfills = savedQueue })
	db := newRemoteBuildAdoptTestDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_template_replica_template_node ON t_cube_template_replica(template_id,node_id)").Error)
	require.NoError(t, db.Exec("ALTER TABLE t_cube_template_definition ADD COLUMN alias_key TEXT GENERATED ALWAYS AS (display_name) VIRTUAL").Error)
	t.Cleanup(func() { sqlDB.Close() })
	id := generateTemplateID()
	t.Cleanup(func() { invalidateTemplateCaches(id) })
	a := readyDistributeArtifact("rfs-" + id)
	req := &types.CreateTemplateFromImageReq{Request: &types.Request{RequestID: id}, InstanceType: "cubebox", TemplateID: id, Backend: "xfs"}
	req.SourceImageRef = "docker.io/library/nginx:latest"
	req.WritableLayerSize = "4Gi"
	req.Alias = "fast-template"
	raw, err := marshalTemplateImageJobRequest(req)
	require.NoError(t, err)
	job := newCreateTemplateImageJobRecord("job-"+id, req, raw, 1, "")
	job.ArtifactID = a.ArtifactID
	job.Status = JobStatusRunning
	job.Phase = JobPhaseDistributing
	require.NoError(t, db.Create(job).Error)
	generated := replicaReq()
	generated.Backend = "xfs"
	generated.Annotations = map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: id, constants.CubeAnnotationsAppSnapshotCreate: "true"}
	cfg := &config.CommonConf{DistributionWorkers: 2}
	orig := distributionConfig
	distributionConfig = func() *config.Config { return &config.Config{Common: cfg} }
	t.Cleanup(func() { distributionConfig = orig })
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(verifyArtifactServability, func(context.Context, *models.RootfsArtifact) error { return nil })
	p.ApplyFunc(resolveTemplateNodes, func(string, []string) ([]*node.Node, error) { return nodes, nil })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	p.ApplyFunc(upsertArtifactNodePlacement, func(context.Context, string, string, string, string) error { return nil })
	p.ApplyFunc(sandbox.ConstructCubeletReq, func(context.Context, *types.CreateCubeSandboxReq) (*cubeboxv1.RunCubeSandboxRequest, error) {
		return &cubeboxv1.RunCubeSandboxRequest{}, nil
	})
	return &pipelineFixture{req, generated, job, a, cfg, p}
}

func (f *pipelineFixture) run(ctx context.Context) error {
	return finishTemplateImageJobAfterArtifact(ctx, f.job.JobID, f.req, f.artifact, f.generated, false)
}

func TestReplicaPipelineOverlapsSlowDownload(t *testing.T) {
	f := setupPipeline(t, testNode("fast", "10.0.0.1"), testNode("slow", "10.0.0.2"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := make(chan struct{})
	f.p.ApplyFunc(cubelet.CreateImage, func(ctx context.Context, ip string, _ *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		if ip == "10.0.0.2" {
			select {
			case <-started:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return okCreateImage()
	})
	f.p.ApplyFunc(cubelet.AppSnapshot, func(ctx context.Context, ip string, _ *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		if ip == "10.0.0.1" {
			if _, err := GetDefinition(ctx, f.req.TemplateID); err != nil {
				t.Errorf("snapshot before registration: %v", err)
			}
			close(started)
		}
		return okSnapshot(), nil
	})
	require.NoError(t, f.run(ctx))
	require.NoError(t, ctx.Err())
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.Equal(t, JobStatusReady, job.Status)
	rows, err := ListReplicas(ctx, f.req.TemplateID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.Equal(t, ReplicaStatusReady, r.Status)
	}
}

func TestReplicaPipelineNoDownloadNoDefinition(t *testing.T) {
	f := setupPipeline(t, testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"))
	f.p.ApplyFunc(cubelet.CreateImage, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		return nil, errors.New("test outage")
	})
	var calls atomic.Int32
	f.p.ApplyFunc(cubelet.AppSnapshot, func(context.Context, string, *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		calls.Add(1)
		return okSnapshot(), nil
	})
	ctx := context.Background()
	require.ErrorContains(t, f.run(ctx), "test outage")
	require.Zero(t, calls.Load())
	_, err := GetDefinition(ctx, f.req.TemplateID)
	require.ErrorIs(t, err, ErrTemplateNotFound)
}

func TestReplicaPipelinePreservesGroupedBuildsAndRedo(t *testing.T) {
	for _, tc := range []struct {
		source, generated, op string
		attempt               int32
	}{
		{"jfs", "", JobOperationCreate, 1}, {"", "cubestor", JobOperationCreate, 1}, {"xfs", "xfs", JobOperationRedo, 1}, {"xfs", "xfs", JobOperationCreate, 2},
	} {
		job := &models.TemplateImageJob{Operation: tc.op, AttemptNo: tc.attempt}
		req := &types.CreateTemplateFromImageReq{Backend: tc.source}
		generated := replicaReq()
		generated.Backend = tc.generated
		require.Nil(t, newReplicaPipeline(job, req, generated, replicaRunOptions{}, nil))
	}
}

// SQLite has one connection in these tests and no session locks. Model
// lock ownership, while retaining the real job/definition transactions.
func (f *pipelineFixture) enableEarly(t *testing.T, k int) {
	t.Helper()
	t.Setenv(envImageJobReconcileDisabled, "false")
	f.config.TemplateReadyReplicas = k
	var held atomic.Bool
	f.p.ApplyFunc(replicaLockHeld, func(context.Context, string) (bool, error) { return held.Load(), nil })
	f.p.ApplyFunc(reserveReplicaSession, func() bool { heldReplicaSessions.Add(1); return true })
	f.p.ApplyFunc(tryReplicaLock, func(_ context.Context, id string) (*pinnedLock, error) {
		if id != f.job.JobID {
			t.Errorf("wrong job ID %q", id)
		}
		if !held.CompareAndSwap(false, true) {
			return nil, nil
		}
		return &pinnedLock{db: store.db, ping: func(context.Context) error { return nil }, release: func() error { held.Store(false); return nil }}, nil
	})
}

func capturePipelineEvents(t *testing.T) <-chan *webhook.CapturedEvent {
	t.Helper()
	p, err := webhook.NewBufferedPublisher(8)
	require.NoError(t, err)
	SetWebhookPublisher(p)
	t.Cleanup(func() { SetWebhookPublisher(nil) })
	return p.Events()
}

func requireBuildCompletion(t *testing.T, events <-chan *webhook.CapturedEvent, ready int) {
	t.Helper()
	select {
	case captured := <-events:
		data, err := webhook.MapToProtocol(captured)
		require.NoError(t, err)
		event, err := webhook.Encode(captured, data)
		require.NoError(t, err)
		require.Equal(t, webhook.TypeTemplateBuildCompleted, event.Type())
		require.True(t, data.HasReadyNodeCount)
		require.EqualValues(t, ready, data.ReadyNodeCount)
	case <-time.After(time.Second):
		t.Fatal("missing build completion event")
	}

	require.Empty(t, events)
}

// Simulate a database failure at the threshold. The final write after
// worker join must retry the transition and announce the committed count.
func TestReplicaPipelineRetriesFirstReadyWrite(t *testing.T) {
	f := setupPipeline(t, testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"))
	f.enableEarly(t, 1)
	events := capturePipelineEvents(t)
	require.NoError(t, store.db.Exec(`CREATE TRIGGER fail_early BEFORE UPDATE ON t_cube_template_image_job
 WHEN NEW.status = 'READY' AND NEW.ready_node_count = 1
 BEGIN SELECT RAISE(ABORT, 'first READY write failed'); END`).Error)
	f.p.ApplyFunc(cubelet.CreateImageWithContext, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		return okCreateImage()
	})
	f.p.ApplyFunc(cubelet.AppSnapshot, func(context.Context, string, *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		return okSnapshot(), nil
	})
	require.NoError(t, f.run(context.Background()))
	requireBuildCompletion(t, events, 2)
}

func TestReplicaPipelineRespectsTerminalFailure(t *testing.T) {
	f := setupPipeline(t)
	events := capturePipelineEvents(t)
	ctx := context.Background()
	won, err := transitionTemplateImageJob(ctx, f.job.JobID, JobStatusFailed, map[string]any{"error_message": "deleted"})
	require.NoError(t, err)
	require.True(t, won)
	info := &TemplateInfo{TemplateID: f.req.TemplateID, Status: StatusReady}
	require.ErrorContains(t, recordReadyJob(ctx, f.job, info, "", nil), "already terminal")
	require.ErrorIs(t, updateReadyJobCoverage(ctx, f.job.JobID, map[string]any{"ready_node_count": 2}), gorm.ErrRecordNotFound)
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.Equal(t, JobStatusFailed, job.Status)
	require.Equal(t, "deleted", job.ErrorMessage)
	require.Zero(t, job.ReadyNodeCount)
	require.Empty(t, events)
}

func TestReplicaPipelineKeepsRunningAfterPublication(t *testing.T) {
	for _, stage := range []string{"download", "snapshot", "late failure", "lost write"} {
		t.Run(stage, func(t *testing.T) {
			nodes := []*node.Node{testNode("fast", "10.0.0.1"), testNode("slow", "10.0.0.2"), testNode("queued", "10.0.0.3")}
			f := setupPipeline(t, nodes...)
			f.enableEarly(t, 1)
			events := capturePipelineEvents(t)
			from := newBackfillPrepareFixture(t, "xfs")
			f.artifact.ImageConfigJSON = from.artifact.ImageConfigJSON
			f.artifact.WritableLayerSize = "4Gi"
			require.NoError(t, store.db.Create(f.artifact).Error)
			if stage == "lost write" {
				require.NoError(t, store.db.Exec("CREATE TRIGGER fail_late BEFORE UPDATE ON t_cube_template_replica WHEN NEW.node_id = 'slow' AND NEW.status = 'READY' BEGIN SELECT RAISE(ABORT, 'lost write'); END").Error)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			wait := func(ctx context.Context) error {
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			var downloads, snapshots, fastCalls atomic.Int32
			var repaired atomic.Bool
			f.p.ApplyFunc(cubelet.CreateImageWithContext, func(ctx context.Context, ip string, _ *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
				downloads.Add(1)
				if ip == nodes[1].IP && stage == "download" {
					if err := wait(ctx); err != nil {
						return nil, err
					}
				}
				return okCreateImage()
			})
			f.p.ApplyFunc(readNodeTail, func(_ context.Context, _, id, ip string) buildTail {
				return buildTail{NodeID: id, NodeIP: ip, Availability: "unavailable"}
			})
			f.p.ApplyFunc(cubelet.AppSnapshot, func(ctx context.Context, ip string, _ *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
				snapshots.Add(1)
				switch ip {
				case nodes[0].IP:
					fastCalls.Add(1)
					select {
					case <-started:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case nodes[2].IP:
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case nodes[1].IP:
					if stage != "download" && !repaired.Load() {
						if err := wait(ctx); err != nil {
							return nil, err
						}
						if stage == "late failure" {
							return nil, errors.New("snapshot failed on disk")
						}
					}
				}
				return okSnapshot(), nil
			})
			done := make(chan struct{})
			var runErr error
			go func() {
				defer close(done)
				runErr = ContinueTemplateImageJobAfterRemoteBuild(ctx, &RemoteBuildContinuation{
					jobID: f.job.JobID, req: f.req, artifact: f.artifact, generatedReq: f.generated, adopted: true,
				})
			}()
			defer func() { cancel(); <-done }()
			var job *models.TemplateImageJob
			require.Eventually(t, func() bool {
				current, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
				if err == nil && current.Status == JobStatusReady {
					job = current
					return true
				}
				return false
			}, 3*time.Second, time.Millisecond)
			require.EqualValues(t, 1, job.ReadyNodeCount)
			require.EqualValues(t, 3, job.ExpectedNodeCount)
			requireBuildCompletion(t, events, 1)
			require.ErrorIs(t, checkReplicaOwner(ctx, job), ErrTemplateAttemptInProgress)
			_, err := discoverTemplateCleanupTargets(ctx, f.req.TemplateID, "cubebox")
			require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
			_, err = buildRedoSubmissionPlan(ctx, store.db.WithContext(ctx), nil, "new-job", &types.RedoTemplateFromImageReq{TemplateID: f.req.TemplateID})
			require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
			def, err := GetTemplateByAlias(ctx, "fast-template")
			require.NoError(t, err)
			require.Equal(t, StatusReady, def.Status)
			require.NotNil(t, localcache.GetImageStateByNode(def.TemplateID, nodes[0].ID()))
			require.Nil(t, localcache.GetImageStateByNode(def.TemplateID, nodes[1].ID()))
			require.NoError(t, backfillTemplateReplicas(ctx, backfillDefinition{TemplateID: def.TemplateID, InstanceType: def.InstanceType}))
			require.Empty(t, replicaBackfills.ready)
			select {
			case <-done:
				t.Fatal("build returned while an RPC was still blocked")
			default:
			}
			close(release)
			<-done
			require.NoError(t, runErr)
			require.Empty(t, events, "late replicas must not announce a second outcome")
			require.NoError(t, ctx.Err())
			require.EqualValues(t, 3, downloads.Load())
			require.EqualValues(t, 3, snapshots.Load())
			require.NoError(t, checkReplicaOwner(ctx, job))
			require.Zero(t, heldReplicaSessions.Load())
			job, err = getTemplateImageJobRecordByID(ctx, f.job.JobID)
			require.NoError(t, err)
			require.Equal(t, JobStatusReady, job.Status)
			require.Equal(t, JobPhaseReady, job.Phase)
			require.NotNil(t, localcache.GetImageStateByNode(def.TemplateID, nodes[2].ID()))
			if stage == "download" || stage == "snapshot" {
				require.EqualValues(t, 3, job.ReadyNodeCount)
				require.Empty(t, replicaBackfills.ready)
				require.NotNil(t, localcache.GetImageStateByNode(def.TemplateID, nodes[1].ID()))
				return
			}
			require.EqualValues(t, 2, job.ReadyNodeCount)
			require.Nil(t, localcache.GetImageStateByNode(def.TemplateID, nodes[1].ID()))
			require.EqualValues(t, 1, job.FailedNodeCount)
			if stage == "late failure" {
				require.Contains(t, job.ResultJSON, "snapshot failed on disk")
				require.Len(t, reportForJob(job).Tails, 1)
			} else {
				require.NoError(t, store.db.Exec("DROP TRIGGER fail_late").Error)
			}
			require.Len(t, replicaBackfills.ready, 1)
			repaired.Store(true)
			hint := <-replicaBackfills.ready
			require.Equal(t, f.job.JobID, hint.jobID)
			f.p.ApplyFunc(cubelet.CreateImage, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
				return okCreateImage()
			})
			saved := backfillCleanupReplicas
			t.Cleanup(func() { backfillCleanupReplicas = saved })
			backfillCleanupReplicas = func(context.Context, string, []models.TemplateReplica, []*node.Node, string) error { return nil }
			f.p.ApplyFunc(withImageJobReconcileLock, func(_ context.Context, fn func() error) error { return fn() })
			replicaBackfills.run(ctx, backfillHint{templateID: def.TemplateID, jobID: "superseded"})
			require.EqualValues(t, 3, snapshots.Load())
			replicaBackfills.run(ctx, hint)
			replicaBackfills.run(ctx, hint)
			require.EqualValues(t, 4, snapshots.Load())
			require.EqualValues(t, 1, fastCalls.Load())
			require.Empty(t, replicaBackfills.ready)
			require.Empty(t, replicaBackfills.waiting)
			rows, err := ListReplicas(ctx, def.TemplateID)
			require.NoError(t, err)
			require.Empty(t, nodesWithoutReadyReplica(rows, nodes))
		})
	}
}

func TestReplicaPipelineNeverPublishesUnpersistedReplica(t *testing.T) {
	t.Setenv(envImageJobReconcileDisabled, "false")
	f := setupPipeline(t, testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"))
	f.config.TemplateReadyReplicas = 1
	f.p.ApplyFunc(cubelet.CreateImageWithContext, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		return okCreateImage()
	})
	f.p.ApplyFunc(cubelet.AppSnapshot, func(context.Context, string, *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		return okSnapshot(), nil
	})
	require.NoError(t, store.db.Exec("CREATE TRIGGER fail_ready BEFORE UPDATE ON t_cube_template_replica WHEN NEW.status = 'READY' BEGIN SELECT RAISE(ABORT, 'lost write'); END").Error)
	ctx := context.Background()
	require.ErrorContains(t, f.run(ctx), "lost write")
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.Equal(t, JobStatusFailed, job.Status)
	def, err := GetDefinition(ctx, f.req.TemplateID)
	require.NoError(t, err)
	require.NotEqual(t, StatusReady, def.Status)
	require.Empty(t, replicaBackfills.ready)
}

func TestReplicaPipelineThresholdCountsDistinctDurableNodes(t *testing.T) {
	t.Setenv(envImageJobReconcileDisabled, "false")
	a := testNode("a", "10.0.0.1")
	f := setupPipeline(t, a, a, testNode("b", "10.0.0.2"), testNode("c", "10.0.0.3"), testNode("d", "10.0.0.4"))
	f.config.DistributionWorkers = 1
	f.enableEarly(t, 2)
	f.p.ApplyFunc(cubelet.CreateImageWithContext, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		return okCreateImage()
	})
	f.p.ApplyFunc(readNodeTail, func(_ context.Context, _, id, ip string) buildTail {
		return buildTail{NodeID: id, NodeIP: ip, Availability: "unavailable"}
	})
	calls := make(chan string, 5)
	f.p.ApplyFunc(cubelet.AppSnapshot, func(ctx context.Context, ip string, _ *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		calls <- ip
		if ip == "10.0.0.2" {
			return nil, errors.New("node offline")
		}
		return okSnapshot(), nil
	})
	ctx := context.Background()
	require.NoError(t, f.run(ctx))
	close(calls)
	var got []string
	for ip := range calls {
		got = append(got, ip)
	}
	require.ElementsMatch(t, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}, got)
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.Equal(t, JobStatusReady, job.Status)
	require.Equal(t, StatusReady, job.TemplateStatus)
	require.Equal(t, int32(4), job.ExpectedNodeCount)
	require.Equal(t, int32(3), job.ReadyNodeCount)
	require.Equal(t, int32(1), job.FailedNodeCount)
	require.Contains(t, job.ResultJSON, "node offline")
	require.Len(t, reportForJob(job).Tails, 1)
	require.Nil(t, localcache.GetImageStateByNode(f.req.TemplateID, "b"))
	require.NotNil(t, localcache.GetImageStateByNode(f.req.TemplateID, "d"))
}

func TestReplicaPipelineWaitsWhenEarlyPublicationUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, disabled string
		threshold      int
	}{{"default", "false", 0}, {"no repair", "true", 1}, {"unattainable", "false", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envImageJobReconcileDisabled, tc.disabled)
			f := setupPipeline(t, testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"))
			f.config.TemplateReadyReplicas = tc.threshold
			f.p.ApplyFunc(cubelet.CreateImage, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
				return okCreateImage()
			})
			f.p.ApplyFunc(cubelet.AppSnapshot, func(context.Context, string, *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
				return okSnapshot(), nil
			})
			ctx := context.Background()
			require.NoError(t, f.run(ctx))
			rows, err := ListReplicas(ctx, f.req.TemplateID)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.Empty(t, replicaBackfills.ready)
			for _, row := range rows {
				require.Equal(t, ReplicaStatusReady, row.Status)
			}
		})
	}
}

// The SQLite fixture has a single connection. A worker must not pin it
// for early publication and starve the rest of the pool.
func TestReplicaPipelineFallsBackWhenSessionBudgetIsFull(t *testing.T) {
	t.Setenv(envImageJobReconcileDisabled, "false")
	f := setupPipeline(t, testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"))
	f.config.TemplateReadyReplicas = 1
	f.config.DistributionWorkers = 1
	f.p.ApplyFunc(cubelet.CreateImageWithContext, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		return okCreateImage()
	})
	f.p.ApplyFunc(cubelet.AppSnapshot, func(ctx context.Context, ip string, _ *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		if ip == "10.0.0.2" {
			job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
			if err != nil || job.Status != JobStatusRunning {
				t.Errorf("unexpected early publication with a single connection: %v", err)
			}
		}
		return okSnapshot(), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, f.run(ctx))
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.Equal(t, JobStatusReady, job.Status)
	require.EqualValues(t, 2, job.ReadyNodeCount)
	require.Empty(t, replicaBackfills.ready)
	require.Zero(t, heldReplicaSessions.Load())
}

func TestReplicaOwnerLostConnectionCannotOverwriteRepair(t *testing.T) {
	f := setupPipeline(t)
	ctx := context.Background()
	sqlDB, err := store.db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	session := store.db.Session(&gorm.Session{NewDB: true}).WithContext(ctx)
	session.Statement.ConnPool = conn
	o := &replicaOwner{lock: &pinnedLock{db: session, ping: conn.PingContext}}
	child := o.bind(ctx)
	defer o.cancel(nil)
	require.NoError(t, conn.Close())

	// A replacement master has already repaired the node via the pool.
	id := f.req.TemplateID
	require.NoError(t, UpsertReplica(ctx, id, "cubebox", ReplicaStatus{
		NodeID: "slow", Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
	}))
	stale := replicaMutation{row: replicaStatusToModel(id, "cubebox", ReplicaStatus{
		NodeID: "slow", Status: ReplicaStatusFailed, Phase: ReplicaPhaseFailed,
	}), done: make(chan error, 1)}
	o.flush(child, stale)
	require.ErrorIs(t, <-stale.done, sql.ErrConnDone)
	require.ErrorIs(t, context.Cause(child), errReplicaOwnershipLost)
	rows, err := ListReplicas(ctx, id)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, ReplicaStatusReady, rows[0].Status)
}

func TestReplicaOwnerIsolatesBadRow(t *testing.T) {
	f := setupPipeline(t)
	ctx := context.Background()
	require.NoError(t, store.db.Exec("CREATE TRIGGER fail_one BEFORE INSERT ON t_cube_template_replica WHEN NEW.node_id = 'bad' BEGIN SELECT RAISE(ABORT, 'bad replica'); END").Error)
	o := &replicaOwner{
		lock:   &pinnedLock{db: store.db, ping: func(context.Context) error { return nil }},
		writes: make(chan replicaMutation, 1),
	}
	newWrite := func(nodeID string) replicaMutation {
		row := replicaStatusToModel(f.req.TemplateID, "cubebox", ReplicaStatus{NodeID: nodeID, Status: ReplicaStatusReady, Phase: ReplicaPhaseReady})
		return replicaMutation{row: row, done: make(chan error, 1)}
	}
	good, bad := newWrite("good"), newWrite("bad")
	o.writes <- bad
	o.flush(ctx, good)
	require.NoError(t, <-good.done)
	require.ErrorContains(t, <-bad.done, "bad replica")
	rows, err := ListReplicas(ctx, f.req.TemplateID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "good", rows[0].NodeID)
}

// A failed terminal UPDATE (including a process exit before COMMIT) must
// leave neither a live alias nor an event. Replay uses only durable rows.
func TestReplicaPipelineRollbackAndRecovery(t *testing.T) {
	f := setupPipeline(t, testNode("a", "10.0.0.1"))
	ctx := context.Background()
	events := capturePipelineEvents(t)
	f.generated.Annotations[constants.CubeAnnotationRootfsArtifactID] = f.artifact.ArtifactID
	f.p.ApplyFunc(cubelet.CreateImage, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		return okCreateImage()
	})
	f.p.ApplyFunc(cubelet.AppSnapshot, func(context.Context, string, *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		return okSnapshot(), nil
	})
	require.NoError(t, store.db.Exec(`CREATE TRIGGER interrupt_publish BEFORE UPDATE ON t_cube_template_image_job
 WHEN NEW.status = 'READY' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`).Error)
	require.ErrorContains(t, f.run(ctx), "interrupted")
	d, err := GetDefinition(ctx, f.req.TemplateID)
	require.NoError(t, err)
	require.Equal(t, StatusPending, d.Status)
	require.Empty(t, d.DisplayName)
	require.Nil(t, localcache.GetImageStateByNode(f.req.TemplateID, "a"))
	require.Empty(t, events)
	require.NoError(t, store.db.Exec("DROP TRIGGER interrupt_publish").Error)
	held := true
	f.p.ApplyFunc(replicaLockHeld, func(context.Context, string) (bool, error) { return held, nil })
	require.NoError(t, resumeReplicaPublications(ctx))
	require.Empty(t, events)
	held = false
	require.NoError(t, resumeReplicaPublications(ctx))
	require.NoError(t, resumeReplicaPublications(ctx))
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.Equal(t, JobStatusReady, job.Status)
	def, err := GetTemplateByAlias(ctx, f.req.Alias)
	require.NoError(t, err)
	require.Equal(t, f.req.TemplateID, def.TemplateID)
	require.Equal(t, StatusReady, def.Status)
	requireBuildCompletion(t, events, 1)
}

// A download limit of one must still let a second node take a snapshot
// before the first one finishes. Count the failed snapshot, not just pulls.
func TestReplicaPipelineLimitedDownloadsAndSnapshotCounts(t *testing.T) {
	f := setupPipeline(t, testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"))
	f.config.DistributionWorkers = 1
	events := capturePipelineEvents(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var pulls, snaps atomic.Int32
	both := make(chan struct{})
	f.p.ApplyFunc(cubelet.CreateImage, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		if pulls.Add(1) != 1 {
			t.Error("download limit exceeded")
		}
		defer pulls.Add(-1)
		return okCreateImage()
	})
	f.p.ApplyFunc(readNodeTail, func(_ context.Context, _, id, ip string) buildTail {
		return buildTail{NodeID: id, NodeIP: ip, Availability: "unavailable"}
	})
	f.p.ApplyFunc(cubelet.AppSnapshot, func(ctx context.Context, ip string, _ *cubeboxv1.AppSnapshotRequest) (*cubeboxv1.AppSnapshotResponse, error) {
		if snaps.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if ip == "10.0.0.2" {
			return nil, errors.New("snapshot failed")
		}
		return okSnapshot(), nil
	})
	require.NoError(t, f.run(ctx))
	job, err := getTemplateImageJobRecordByID(ctx, f.job.JobID)
	require.NoError(t, err)
	require.EqualValues(t, 1, job.ReadyNodeCount)
	require.EqualValues(t, 1, job.FailedNodeCount)
	require.Equal(t, StatusPartiallyReady, job.TemplateStatus)
	requireBuildCompletion(t, events, 1)
}
