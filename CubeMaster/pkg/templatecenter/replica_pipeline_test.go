// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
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
	db := newRemoteBuildAdoptTestDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	id := generateTemplateID()
	a := readyDistributeArtifact("rfs-" + id)
	req := &types.CreateTemplateFromImageReq{Request: &types.Request{RequestID: id}, InstanceType: "cubebox", TemplateID: id, Backend: "xfs"}
	job := newCreateTemplateImageJobRecord("job-"+id, req, "{}", 1, "")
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
		require.Nil(t, newReplicaPipeline(context.Background(), job, req, generated, replicaRunOptions{}, nil))
	}
}
