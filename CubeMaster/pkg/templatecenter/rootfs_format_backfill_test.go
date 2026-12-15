// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
)

// setBackfillArtifactEROFS stamps f.artifact with a valid manifest and
// digests so it passes ensureArtifactDistributable's erofs gate, the same
// way a real finalizeRemoteEROFSArtifact write would have.
func setBackfillArtifactEROFS(t *testing.T, artifact *models.RootfsArtifact) {
	t.Helper()
	m := erofsTestManifest(t)
	raw, err := m.Marshal()
	require.NoError(t, err)
	digest, err := m.Digest()
	require.NoError(t, err)
	layout, err := m.CompositeDigest()
	require.NoError(t, err)
	artifact.RootfsFormat = RootfsFormatEROFS
	artifact.RootfsManifest = string(raw)
	artifact.RootfsManifestDigest = digest
	artifact.Ext4SHA256 = layout
	artifact.Ext4SizeBytes = m.CompositeSize
}

// The replica-backfill sweep's non-jfs branch must exclude nodes that cannot
// run the artifact's rootfs format from its "missing replica" targets,
// before it ever calls backfillDistribute -- an incapable node must not be
// recorded as a failed replica, and must become eligible again once it
// reports the capability.
func TestBackfillTemplateReplicasExcludesIncapableNodeForEROFS(t *testing.T) {
	f := newBackfillPrepareFixture(t, "xfs")
	setBackfillArtifactEROFS(t, f.artifact)
	f.nodes = []*node.Node{capableNode("node-a", "10.0.0.1"), incapableNode("node-b", "10.0.0.2")}
	f.stub(t)

	def := backfillDefinition{TemplateID: "tpl-erofs-backfill", InstanceType: "cubebox", RootfsArtifactID: f.artifact.ArtifactID}
	if err := backfillTemplateReplicas(context.Background(), def); err != nil {
		t.Fatalf("backfillTemplateReplicas: %v", err)
	}
	if len(f.distCalls) != 1 {
		t.Fatalf("distribute calls = %d, want 1", len(f.distCalls))
	}
	targets := f.distCalls[0].targets
	if len(targets) != 1 || targets[0].ID() != "node-a" {
		t.Fatalf("distribute targets = %v, want only node-a (node-b does not report the erofs capability)", targets)
	}
}

// The jfs/shared-remote branch (placement-only backfill) must apply the same
// exclusion before computing missing placements.
func TestBackfillTemplateReplicasExcludesIncapableNodeForEROFSJFS(t *testing.T) {
	f := newBackfillPrepareFixture(t, "jfs")
	setBackfillArtifactEROFS(t, f.artifact)
	f.nodes = []*node.Node{capableNode("node-a", "10.0.0.1"), incapableNode("node-b", "10.0.0.2")}
	f.stub(t)

	def := backfillDefinition{TemplateID: "tpl-erofs-backfill-jfs", InstanceType: "cubebox", RootfsArtifactID: f.artifact.ArtifactID}
	if err := backfillTemplateReplicas(context.Background(), def); err != nil {
		t.Fatalf("backfillTemplateReplicas: %v", err)
	}
	if len(f.distCalls) != 1 {
		t.Fatalf("distribute calls = %d, want 1", len(f.distCalls))
	}
	targets := f.distCalls[0].targets
	if len(targets) != 1 || targets[0].ID() != "node-a" {
		t.Fatalf("jfs backfill distribute targets = %v, want only node-a", targets)
	}
}

// Regression: an ext4 artifact (the status quo) must not have any node
// excluded by this filtering.
func TestBackfillTemplateReplicasExt4UnaffectedByFiltering(t *testing.T) {
	f := newBackfillPrepareFixture(t, "xfs")
	f.nodes = []*node.Node{capableNode("node-a", "10.0.0.1"), incapableNode("node-b", "10.0.0.2")}
	f.stub(t)

	def := backfillDefinition{TemplateID: "tpl-ext4-backfill", InstanceType: "cubebox", RootfsArtifactID: f.artifact.ArtifactID}
	if err := backfillTemplateReplicas(context.Background(), def); err != nil {
		t.Fatalf("backfillTemplateReplicas: %v", err)
	}
	if len(f.distCalls) != 1 || len(f.distCalls[0].targets) != 2 {
		t.Fatalf("distribute targets = %v, want both nodes for an ext4 artifact", f.distCalls[0].targets)
	}
}
