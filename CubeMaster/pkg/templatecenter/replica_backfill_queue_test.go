// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
)

func TestBackfillQueueBoundsAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		q := newBackfillQueue(1)
		h := backfillHint{templateID: "first", jobID: "owner"}
		other := backfillHint{templateID: "other"}
		q.enqueue(h)
		q.enqueue(other)
		require.Equal(t, h, <-q.ready)
		for attempt := 0; attempt < 3; attempt++ {
			q.retry(ctx, h)
			q.retry(ctx, other)
			require.Len(t, q.waiting, 1)
			// An unavailable node must not block unrelated work.
			q.enqueue(other)
			require.Equal(t, other, <-q.ready)
			time.Sleep((time.Second << attempt) - time.Millisecond)
			require.Empty(t, q.ready)
			time.Sleep(time.Millisecond)
			synctest.Wait()
			require.Len(t, q.ready, 1)
			h = <-q.ready
			require.Equal(t, "first", h.templateID)
			require.Equal(t, attempt+1, h.retries)
			require.Empty(t, q.waiting)
		}
		q.retry(ctx, h)
		require.Empty(t, q.waiting)
		q.retry(ctx, other)
		cancel()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Empty(t, q.waiting)
		require.Empty(t, q.ready)
	})
}

// A new master starts with an empty queue. Its normal sweep must reconstruct
// the continuation from persistent state without exceeding the per-turn cap.
func TestBackfillQueueRestartContinuesLargeEarlyBuild(t *testing.T) {
	t.Setenv(envImageJobReconcileDisabled, "false")
	saved, oldConfig := replicaBackfills, distributionConfig
	t.Cleanup(func() { replicaBackfills = saved; distributionConfig = oldConfig })
	replicaBackfills = newBackfillQueue(1)
	distributionConfig = func() *config.Config { return &config.Config{Common: &config.CommonConf{TemplateReadyReplicas: 1}} }
	f := newBackfillPrepareFixture(t, "xfs")
	f.job.Operation = JobOperationCreate
	f.job.Status = JobStatusReady
	f.job.AttemptNo = 1
	f.job.ExpectedNodeCount = backfillMaxTargetsPerSweep + 2
	f.job.ReadyNodeCount = 1
	for i := 1; i <= backfillMaxTargetsPerSweep+1; i++ {
		f.nodes = append(f.nodes, testNode(fmt.Sprintf("node-%d", i), fmt.Sprintf("10.0.0.%d", i)))
	}
	f.stub(t)
	// Restart releases the old database session. The next master can acquire
	// the job's advisory lock before repairing the remaining replicas.
	patches := gomonkey.ApplyFunc(tryReplicaLock, func(context.Context, string) (*pinnedLock, error) {
		return &pinnedLock{release: func() error { return nil }}, nil
	})
	t.Cleanup(patches.Reset)
	def := backfillDefinition{TemplateID: "recover", InstanceType: "cubebox", RootfsArtifactID: f.artifact.ArtifactID}
	t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })
	require.NoError(t, backfillTemplateReplicas(context.Background(), def))
	require.Len(t, f.snapshotCalls, backfillMaxTargetsPerSweep)
	require.Len(t, replicaBackfills.ready, 1)
	require.Equal(t, backfillHint{templateID: def.TemplateID, jobID: f.job.JobID}, <-replicaBackfills.ready)
}
