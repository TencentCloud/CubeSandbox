// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// jfs and cubestor keep replica rows meaning "built the shared package":
// distribution only caches the ext4 and must not fabricate replica rows, on any
// alias or spelling of the backend.
func TestDistributionReplicaWriteMode(t *testing.T) {
	for _, backend := range []string{"jfs", "JuiceFS", "juicefs", "cubestor", "Cubestor"} {
		if got := jobReplicaWrite(backend); got != replicaWriteNone {
			t.Fatalf("backend %q must not write replica rows during distribution, got %v", backend, got)
		}
	}
	for _, backend := range []string{"xfs", "cubecow", ""} {
		if got := jobReplicaWrite(backend); got != replicaWriteOwner {
			t.Fatalf("backend %q must write owner replica rows during distribution, got %v", backend, got)
		}
	}
}

// cubestor partitions template builds by CPU/kernel host-fact class (one
// representative per class, just like JFS) so each incompatible class gets its
// own physical memory+rootfs variant on the shared remote store. Non-variant
// builds still collapse to a single node so two writers cannot race on the
// same unvarianted build rootfs name.
func TestTemplateBuildTargetsBuildsCubestorPerHostFactGroup(t *testing.T) {
	a, b := testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2")
	c, unknown := testNode("c", "10.0.0.3"), testNode("unknown", "10.0.0.4")
	a.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	b.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	c.HostFacts = &node.HostFacts{CPUIDHash: "cpu-b", HostKernelRelease: "6.6.0"}
	a.SetSchedulingDisabled(true)

	for i := 0; i < 20; i++ {
		got := templateBuildTargets("cubestor", true, []*node.Node{a, b, c, unknown})
		if len(got) != 2 {
			t.Fatalf("cubestor targets = %+v, want one per known host-fact group", got)
		}
		seen := map[string]string{}
		for _, n := range got {
			seen[n.HostFacts.CPUIDHash+"|"+n.HostFacts.HostKernelRelease] = n.ID()
		}
		if seen["cpu-a|5.15.0"] != "b" || seen["cpu-b|6.6.0"] != "c" {
			t.Fatalf("selected groups = %v, want schedulable b and c", seen)
		}
	}
	if got := templateBuildTargets("cubestor", false, []*node.Node{a, b, c}); len(got) != 3 {
		t.Fatalf("non-template cubestor targets = %d, want every node", len(got))
	}
	if got := templateBuildTargets("cubestor", true, nil); len(got) != 0 {
		t.Fatalf("cubestor targets of no node = %d", len(got))
	}
}

func TestTemplateBuildTargetsBuildsJFSOnOneSchedulableNode(t *testing.T) {
	a, b, c := testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"), testNode("c", "10.0.0.3")
	for _, n := range []*node.Node{a, b, c} {
		n.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	}
	a.SetSchedulingDisabled(true)
	c.SetSchedulingDisabled(true)
	all := []*node.Node{a, b, c}

	if got := templateBuildTargets("xfs", true, all); len(got) != 3 {
		t.Fatalf("xfs targets = %d, want every node", len(got))
	}
	if got := templateBuildTargets("jfs", false, all); len(got) != 3 {
		t.Fatalf("non-template JFS targets = %d, want every node", len(got))
	}
	for i := 0; i < 20; i++ {
		got := templateBuildTargets("jfs", true, all)
		if len(got) != 1 || got[0] != b {
			t.Fatalf("jfs targets = %+v, want only the schedulable node", got)
		}
	}
	b.SetSchedulingDisabled(true)
	if got := templateBuildTargets("jfs", true, all); len(got) != 1 {
		t.Fatalf("jfs targets with every node cordoned = %d, want one", len(got))
	}
	if got := templateBuildTargets("jfs", true, nil); len(got) != 0 {
		t.Fatalf("jfs targets of no node = %d", len(got))
	}
}

func TestTemplateBuildTargetsBuildsOneJFSVariantPerHostFactGroup(t *testing.T) {
	a, b := testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2")
	c, unknown := testNode("c", "10.0.0.3"), testNode("unknown", "10.0.0.4")
	a.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	b.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	c.HostFacts = &node.HostFacts{CPUIDHash: "cpu-b", HostKernelRelease: "6.6.0"}

	got := templateBuildTargets("jfs", true, []*node.Node{a, b, c, unknown})
	if len(got) != 2 {
		t.Fatalf("jfs targets = %d, want one per known group", len(got))
	}
	seen := map[string]bool{}
	for _, n := range got {
		seen[n.HostFacts.CPUIDHash+"|"+n.HostFacts.HostKernelRelease] = true
	}
	if !seen["cpu-a|5.15.0"] || !seen["cpu-b|6.6.0"] {
		t.Fatalf("selected groups = %v", seen)
	}
}

func TestJFSRedoCleanupLocatorsUseSelectedHostFactGroups(t *testing.T) {
	a, b := testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2")
	c := testNode("c", "10.0.0.3")
	a.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	b.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	c.HostFacts = &node.HostFacts{CPUIDHash: "cpu-b", HostKernelRelease: "6.6.0"}
	variantA, _, ok := hostcompat.TemplateVariantID("tpl-a", "cpu-a", "5.15.0")
	if !ok {
		t.Fatal("derive existing variant")
	}

	locators := jfsRedoCleanupLocators("tpl-a", []models.TemplateReplica{{
		NodeID:            "old-owner",
		NodeIP:            "10.0.0.9",
		TemplateVariantID: variantA,
		Status:            ReplicaStatusReady,
	}}, []*node.Node{a, b, c})

	if len(locators) != 1 {
		t.Fatalf("cleanup locators = %+v, want one existing HostFact variant", locators)
	}
	if locators[0].NodeID != "a" || locators[0].TemplateVariantID != variantA {
		t.Fatalf("cleanup locator = %+v, want selected group representative and physical variant", locators[0])
	}
}

func TestJFSRedoReplicaRowsBecomeUnavailableBeforeDelete(t *testing.T) {
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.TemplateReplica{}))
	oldDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldDB })

	target := testNode("new-owner", "10.0.0.2")
	target.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	variantID, _, ok := hostcompat.TemplateVariantID("tpl-a", "cpu-a", "5.15.0")
	require.True(t, ok)
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Create(&models.TemplateReplica{
		TemplateID:        "tpl-a",
		NodeID:            "old-owner",
		TemplateVariantID: variantID,
		Status:            ReplicaStatusReady,
	}).Error)

	require.NoError(t, markJFSRedoReplicaRowsUnavailable(context.Background(), "tpl-a", []string{variantID}))
	var marked models.TemplateReplica
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND template_variant_id = ?", "tpl-a", variantID).
		First(&marked).Error)
	require.Equal(t, ReplicaStatusFailed, marked.Status)

	require.NoError(t, deleteJFSRedoReplicaRows(context.Background(), "tpl-a", []string{variantID}))
	var count int64
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND template_variant_id = ?", "tpl-a", variantID).
		Count(&count).Error)
	require.Zero(t, count)
}

func TestResolveReadyTemplateReplicaComponents(t *testing.T) {
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.TemplateReplica{}))
	oldDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldDB })

	rows := []models.TemplateReplica{
		// Heterogeneous XFS template: master (PVM) sorts before compute (BM).
		{TemplateID: "tpl-xfs", NodeID: "node-a-pvm", Status: ReplicaStatusReady, KernelVersion: "vmlinux-pvm", ShimVersion: "shim-pvm"},
		{TemplateID: "tpl-xfs", NodeID: "node-b-bm", Status: ReplicaStatusReady, KernelVersion: "vmlinux-bm", GuestImageVersion: "img-bm", AgentVersion: "agent-bm", ShimVersion: "shim-bm"},
		{TemplateID: "tpl-xfs", NodeID: "node-c-dirty", Status: ReplicaStatusReady, CleanupRequired: true, KernelVersion: "vmlinux-stale"},
		// Heterogeneous JFS v1 template: PVM variant vs BM variant.
		{TemplateID: "tpl-jfs", NodeID: "node-a-pvm", TemplateVariantID: "var-pvm", Status: ReplicaStatusReady, KernelVersion: "vmlinux-pvm"},
		{TemplateID: "tpl-jfs", NodeID: "node-b-bm", TemplateVariantID: "var-bm", Status: ReplicaStatusReady, KernelVersion: "vmlinux-bm", ShimVersion: "shim-bm"},
		// Legacy JFS template: single shared builder replica.
		{TemplateID: "tpl-legacy-jfs", NodeID: "builder", Status: ReplicaStatusReady, KernelVersion: "vmlinux-legacy"},
	}
	for i := range rows {
		require.NoError(t, db.Table(constants.TemplateReplicaTableName).Create(&rows[i]).Error)
	}

	ctx := context.Background()

	// XFS picks the target node's own replica, never the lexicographically-first PVM master.
	got, ok, err := resolveReadyTemplateReplicaComponents(ctx, "tpl-xfs", "node-b-bm", "", false)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "vmlinux-bm", got.Kernel)
	require.Equal(t, "img-bm", got.GuestImage)
	require.Equal(t, "agent-bm", got.Agent)
	require.Equal(t, "shim-bm", got.Shim)

	// XFS does not fall back to another node's replica when target has no schedulable row.
	_, ok, err = resolveReadyTemplateReplicaComponents(ctx, "tpl-xfs", "node-c-dirty", "", false)
	require.NoError(t, err)
	require.False(t, ok)

	// JFS v1 picks the matched variant even when scheduled onto a non-builder node.
	got, ok, err = resolveReadyTemplateReplicaComponents(ctx, "tpl-jfs", "node-bm-peer", "var-bm", false)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "vmlinux-bm", got.Kernel)
	require.Equal(t, "shim-bm", got.Shim)

	// Legacy JFS falls back to the shared builder replica when allowAnyReady is true.
	got, ok, err = resolveReadyTemplateReplicaComponents(ctx, "tpl-legacy-jfs", "node-peer", "", true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "vmlinux-legacy", got.Kernel)
}

func TestPrepareJFSRedoRejectsTemplateInUseBeforeCleanup(t *testing.T) {
	oldCheck := redoTemplateInUse
	redoTemplateInUse = func(_ context.Context, templateID, instanceType string) (bool, error) {
		require.Equal(t, "tpl-a", templateID)
		require.Equal(t, "cubebox", instanceType)
		return true, nil
	}
	t.Cleanup(func() { redoTemplateInUse = oldCheck })

	err := prepareRedoTemplateReplicas(
		context.Background(), "tpl-a", "cubebox", nil, nil, "jfs",
	)
	require.ErrorIs(t, err, ErrTemplateInUse)
}

func TestDeleteJFSTemplateCleansUpOwningLocatorOnly(t *testing.T) {
	origReplicaCleanup, origArtifactCleanup := runReplicaCleanup, runArtifactCleanup
	origMetadataCleanup, origJobCleanup := runMetadataCleanup, runTemplateJobCleanup
	origInUse := runInUseCheck
	t.Cleanup(func() {
		runReplicaCleanup, runArtifactCleanup = origReplicaCleanup, origArtifactCleanup
		runMetadataCleanup, runTemplateJobCleanup = origMetadataCleanup, origJobCleanup
		runInUseCheck = origInUse
	})
	noop := func(context.Context, string) error { return nil }
	runArtifactCleanup = func(context.Context, string, *templateCleanupTargets) error { return nil }
	runMetadataCleanup, runTemplateJobCleanup = noop, noop
	runInUseCheck = func(context.Context, string, string) (bool, error) { return false, nil }

	run := func(backend string) []templateCleanupLocator {
		var got []templateCleanupLocator
		runReplicaCleanup = func(_ context.Context, _ string, locators []templateCleanupLocator, _ string) error {
			got = locators
			return nil
		}
		err := deleteTemplateWithTargets(context.Background(), "tpl-1", &templateCleanupTargets{
			InstanceType: cubeboxv1.InstanceType_cubebox.String(),
			Definition:   &models.TemplateDefinition{TemplateID: "tpl-1", Status: StatusReady, StorageBackend: backend},
			Locators:     []templateCleanupLocator{{NodeID: "a", NodeIP: "10.0.0.1"}},
		}, DeleteTemplateOptions{})
		if err != nil {
			t.Fatalf("delete %s template: %v", backend, err)
		}
		return got
	}
	if got := run("xfs"); len(got) != 1 {
		t.Fatalf("xfs cleanup locators = %+v, want the replica only", got)
	}
	got := run("jfs")
	if len(got) != 1 || got[0].NodeID != "a" {
		t.Fatalf("jfs cleanup locators = %+v, want only the owning locator", got)
	}
}

func TestDeleteCubestorTemplateCleansUpEveryHealthyNode(t *testing.T) {
	origReplicaCleanup, origArtifactCleanup := runReplicaCleanup, runArtifactCleanup
	origMetadataCleanup, origJobCleanup := runMetadataCleanup, runTemplateJobCleanup
	origInUse, origNodes := runInUseCheck, cubestorCleanupNodes
	t.Cleanup(func() {
		runReplicaCleanup, runArtifactCleanup = origReplicaCleanup, origArtifactCleanup
		runMetadataCleanup, runTemplateJobCleanup = origMetadataCleanup, origJobCleanup
		runInUseCheck, cubestorCleanupNodes = origInUse, origNodes
	})
	noop := func(context.Context, string) error { return nil }
	runArtifactCleanup = func(context.Context, string, *templateCleanupTargets) error { return nil }
	runMetadataCleanup, runTemplateJobCleanup = noop, noop
	runInUseCheck = func(context.Context, string, string) (bool, error) { return false, nil }
	cubestorCleanupNodes = func(string) []*node.Node {
		return []*node.Node{
			testNode("a", "10.0.0.1"),
			testNode("b", "10.0.0.2"),
			testNode("c", "10.0.0.3"),
		}
	}

	var got []templateCleanupLocator
	runReplicaCleanup = func(_ context.Context, _ string, locators []templateCleanupLocator, _ string) error {
		got = locators
		return nil
	}
	err := deleteTemplateWithTargets(context.Background(), "tpl-cubestor", &templateCleanupTargets{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Definition:   &models.TemplateDefinition{TemplateID: "tpl-cubestor", Status: StatusReady, StorageBackend: "cubestor"},
		Locators:     []templateCleanupLocator{{NodeID: "a", NodeIP: "10.0.0.1"}},
	}, DeleteTemplateOptions{})
	require.NoError(t, err)
	require.Equal(t, []templateCleanupLocator{
		{NodeID: "a", NodeIP: "10.0.0.1"},
		{NodeID: "b", NodeIP: "10.0.0.2"},
		{NodeID: "c", NodeIP: "10.0.0.3"},
	}, got)
}

func TestDeleteCubestorTemplateExpandsEveryVariantToHealthyNodes(t *testing.T) {
	origReplicaCleanup, origArtifactCleanup := runReplicaCleanup, runArtifactCleanup
	origMetadataCleanup, origJobCleanup := runMetadataCleanup, runTemplateJobCleanup
	origInUse, origNodes := runInUseCheck, cubestorCleanupNodes
	t.Cleanup(func() {
		runReplicaCleanup, runArtifactCleanup = origReplicaCleanup, origArtifactCleanup
		runMetadataCleanup, runTemplateJobCleanup = origMetadataCleanup, origJobCleanup
		runInUseCheck, cubestorCleanupNodes = origInUse, origNodes
	})
	noop := func(context.Context, string) error { return nil }
	runArtifactCleanup = func(context.Context, string, *templateCleanupTargets) error { return nil }
	runMetadataCleanup, runTemplateJobCleanup = noop, noop
	runInUseCheck = func(context.Context, string, string) (bool, error) { return false, nil }
	cubestorCleanupNodes = func(string) []*node.Node {
		return []*node.Node{
			testNode("a", "10.0.0.1"),
			testNode("b", "10.0.0.2"),
			testNode("c", "10.0.0.3"),
		}
	}

	var got []templateCleanupLocator
	runReplicaCleanup = func(_ context.Context, _ string, locators []templateCleanupLocator, _ string) error {
		got = locators
		return nil
	}
	err := deleteTemplateWithTargets(context.Background(), "tpl-cubestor", &templateCleanupTargets{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Definition:   &models.TemplateDefinition{TemplateID: "tpl-cubestor", Status: StatusReady, StorageBackend: "cubestor"},
		Locators: []templateCleanupLocator{
			{NodeID: "a", NodeIP: "10.0.0.1", TemplateVariantID: "tpl-cubestor-hf1-v1"},
			{NodeID: "c", NodeIP: "10.0.0.3", TemplateVariantID: "tpl-cubestor-hf1-v2"},
		},
	}, DeleteTemplateOptions{})
	require.NoError(t, err)
	require.Equal(t, []templateCleanupLocator{
		{NodeID: "a", NodeIP: "10.0.0.1", TemplateVariantID: "tpl-cubestor-hf1-v1"},
		{NodeID: "c", NodeIP: "10.0.0.3", TemplateVariantID: "tpl-cubestor-hf1-v2"},
		{NodeID: "b", NodeIP: "10.0.0.2", TemplateVariantID: "tpl-cubestor-hf1-v1"},
		{NodeID: "c", NodeIP: "10.0.0.3", TemplateVariantID: "tpl-cubestor-hf1-v1"},
		{NodeID: "a", NodeIP: "10.0.0.1", TemplateVariantID: "tpl-cubestor-hf1-v2"},
		{NodeID: "b", NodeIP: "10.0.0.2", TemplateVariantID: "tpl-cubestor-hf1-v2"},
	}, got)
}

func TestCubestorRedoCleanupExpandsSelectedVariantToHealthyNodes(t *testing.T) {
	origNodes := cubestorCleanupNodes
	origCleanupRPC := cleanupTemplateOnCubelet
	origAddr := getCubeletAddrForDelete
	t.Cleanup(func() {
		cubestorCleanupNodes = origNodes
		cleanupTemplateOnCubelet = origCleanupRPC
		getCubeletAddrForDelete = origAddr
	})

	a, b, c := testNode("a", "10.0.0.1"), testNode("b", "10.0.0.2"), testNode("c", "10.0.0.3")
	a.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	b.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "5.15.0"}
	c.HostFacts = &node.HostFacts{CPUIDHash: "cpu-b", HostKernelRelease: "6.6.0"}
	variantA, _, ok := hostcompat.TemplateVariantID("tpl-cs", "cpu-a", "5.15.0")
	require.True(t, ok)
	variantB, _, ok := hostcompat.TemplateVariantID("tpl-cs", "cpu-b", "6.6.0")
	require.True(t, ok)

	cubestorCleanupNodes = func(string) []*node.Node { return []*node.Node{a, b, c} }
	getCubeletAddrForDelete = func(ip string) string { return ip }
	var cleaned []string
	cleanupTemplateOnCubelet = func(_ context.Context, addr string, req *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
		cleaned = append(cleaned, addr+"|"+req.GetTemplateID()+"|"+req.GetBackend())
		return &cubeboxv1.CleanupTemplateResponse{}, nil
	}

	replicas := []models.TemplateReplica{
		{NodeID: "a", NodeIP: "10.0.0.1", InstanceType: "cubebox", TemplateVariantID: variantA, Status: ReplicaStatusReady},
		{NodeID: "c", NodeIP: "10.0.0.3", InstanceType: "cubebox", TemplateVariantID: variantB, Status: ReplicaStatusReady},
	}
	err := cleanupTemplateReplicasOnNodes(context.Background(), "tpl-cs", replicas, []*node.Node{a}, "cubestor")
	require.NoError(t, err)
	require.Equal(t, []string{
		"10.0.0.1|" + variantA + "|cubestor",
		"10.0.0.2|" + variantA + "|cubestor",
		"10.0.0.3|" + variantA + "|cubestor",
	}, cleaned)
}

func sharedNode(id, kernel, mt string) *node.Node {
	return &node.Node{InsID: id, Healthy: true, NodeLabels: map[string]string{constants.LabelMachineType: mt}, HostFacts: &node.HostFacts{CPUIDHash: "cpu", HostKernelRelease: kernel}}
}

func TestSharedVariantRollingUpgrade(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&models.TemplateReplica{}))
	old := store.db
	store.db = db
	t.Cleanup(func() { store.db = old })
	a, b := sharedNode("a", "6.6.1", "T"), sharedNode("b", "6.6.2", "T")
	idA, _ := jfsNodeVariantID("tpl", a)
	idB, _ := jfsNodeVariantID("tpl", b)
	r := replicaStatusToModel("tpl", "cubebox", ReplicaStatus{NodeID: a.ID(), TemplateVariantID: idA, OriginHostFactsJSON: nodemeta.RestoreMatchFactsJSON(a.HostFacts), OriginMachineType: "T", Status: ReplicaStatusReady})
	require.NoError(t, db.Create(r).Error)
	check := func(target *node.Node, want string) {
		t.Helper()
		got, err := resolveReadyJFSTemplateVariant(context.Background(), "tpl", target)
		if want == "" {
			require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, want, got)
	}
	check(b, idA) // removed builder
	peer := sharedNode("heartbeat", "", "T")
	check(peer, idA)
	require.Empty(t, templateBuildTargets("jfs", true, []*node.Node{peer}))
	peer.HostFacts.CPUIDHash = ""
	check(peer, "")
	check(sharedNode("missing-kernel", "", ""), "")
	rebound := sharedNode(a.ID(), "6.6.1", "rebound")
	localcache.SetNodeForTest(rebound)
	// A rebind changes the builder, not the package it already wrote.
	check(b, idA)
	check(sharedNode("peer", "6.6.2", "rebound"), "")
	check(rebound, "")
	localcache.SetNodeForTest(sharedNode(a.ID(), "6.6.1", ""))
	check(sharedNode("c", "6.6.1", "other"), "")
	check(sharedNode("d", "6.6.1", ""), "")
	foreign := sharedNode("e", "6.6.2", "T")
	foreign.HostFacts.CPUIDHash = "other"
	check(foreign, "")
	check(nil, idA)
	require.NoError(t, db.Model(r).Update("origin_machine_type", "").Error)
	check(b, "")
	localcache.SetNodeForTest(a) // label bound after creation
	check(b, idA)
	require.NoError(t, db.Model(r).Update("origin_host_facts_json", "").Error)
	check(b, idA) // legacy writer, live builder
	exact := &models.TemplateReplica{TemplateID: "tpl", NodeID: b.ID(), TemplateVariantID: idB, Status: ReplicaStatusReady, OriginHostFactsJSON: nodemeta.RestoreMatchFactsJSON(b.HostFacts), OriginMachineType: "T"}
	require.NoError(t, db.Create(exact).Error)
	check(b, idB)
	require.NoError(t, db.Model(exact).Update("cleanup_required", true).Error)
	check(b, idA)
	require.NoError(t, db.Model(r).Update("status", ReplicaStatusFailed).Error)
	check(b, "")
}

func TestSharedVariantBuildAndRedo(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	a, b, c := sharedNode("a", "6.6.1", "T"), sharedNode("b", "6.6.2", "T"), sharedNode("c", "6.6.1", "other")
	for _, backend := range []string{"jfs", "cubestor"} {
		require.Len(t, templateBuildTargets(backend, true, []*node.Node{a, b}), 1)
		require.Len(t, templateBuildTargets(backend, true, []*node.Node{a, b, c}), 2)
	}
	ids := planPhysicalVariants("tpl", []*node.Node{a, c}, nil)
	require.NotEqual(t, ids[a], ids[c])
	rows := []models.TemplateReplica{{NodeID: "a", TemplateVariantID: ids[a], OriginHostFactsJSON: nodemeta.RestoreMatchFactsJSON(a.HostFacts), OriginMachineType: "T"}, {NodeID: "c", TemplateVariantID: ids[c], OriginHostFactsJSON: nodemeta.RestoreMatchFactsJSON(c.HostFacts), OriginMachineType: "other"}}
	locs := jfsRedoCleanupLocators("tpl", rows, []*node.Node{b})
	require.Len(t, locs, 1)
	require.Equal(t, ids[a], locs[0].TemplateVariantID)
	require.Equal(t, b.ID(), locs[0].NodeID)
	require.NotEqual(t, ids[a], planPhysicalVariants("tpl", []*node.Node{c}, rows)[c])
}

// The kernel-upgrade scenario from the strict hf1 contract: the only READY
// variant was built on the pre-upgrade kernel, the node rebooted into a newer
// one, and no machine type is bound on either side, so no variant matches.
// The failure must name both sides of the mismatch instead of a bare
// "no ready replica" sentinel.
func TestSharedVariantNoCompatibleVariantDiagnostics(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&models.TemplateReplica{}))
	old := store.db
	store.db = db
	t.Cleanup(func() { store.db = old })
	builder := sharedNode("a", "6.6.1", "")
	idOld, _ := jfsNodeVariantID("tpl", builder)
	r := replicaStatusToModel("tpl", "cubebox", ReplicaStatus{NodeID: builder.ID(), TemplateVariantID: idOld, OriginHostFactsJSON: nodemeta.RestoreMatchFactsJSON(builder.HostFacts), Status: ReplicaStatusReady})
	require.NoError(t, db.Create(r).Error)

	upgraded := sharedNode("a", "6.6.2", "")
	idNew, _ := jfsNodeVariantID("tpl", upgraded)
	_, err = resolveReadyJFSTemplateVariant(context.Background(), "tpl", upgraded)
	require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
	var noCompat *sandbox.NoCompatibleVariantError
	require.ErrorAs(t, err, &noCompat)
	require.Equal(t, "tpl", noCompat.TemplateID)
	require.Equal(t, upgraded.ID(), noCompat.NodeID)
	require.Equal(t, "6.6.2", noCompat.TargetKernel)
	require.Equal(t, idNew, noCompat.RequestedVariant)
	require.Len(t, noCompat.ReadyVariants, 1)
	require.Equal(t, idOld, noCompat.ReadyVariants[0].VariantID)
	require.Equal(t, "6.6.1", noCompat.ReadyVariants[0].KernelRelease)
	require.Contains(t, noCompat.Error(), "template redo")

	// A node without usable host facts reports the incomplete-facts shape.
	blind := sharedNode("b", "", "")
	blind.HostFacts.CPUIDHash = ""
	_, err = resolveReadyJFSTemplateVariant(context.Background(), "tpl", blind)
	require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
	require.ErrorAs(t, err, &noCompat)
	require.True(t, noCompat.FactsIncomplete)
	require.Len(t, noCompat.ReadyVariants, 1)
}

func TestSharedVariantLegacyLiveBuilderKeepsBindingBoundary(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	old := sharedNode("builder", "6.6.1", "")
	id, _ := jfsNodeVariantID("tpl", old)
	row := models.TemplateReplica{NodeID: old.ID(), TemplateVariantID: id}
	// The heartbeat has advanced since the build. Its kernel is no longer
	// evidence about the package, but its unbound label is still authoritative.
	localcache.SetNodeForTest(sharedNode("builder", "6.6.2", ""))
	locs := jfsRedoCleanupLocators("tpl", []models.TemplateReplica{row}, []*node.Node{sharedNode("foreign", "6.6.1", "T")})
	require.Empty(t, locs)
	locs = jfsRedoCleanupLocators("tpl", []models.TemplateReplica{row}, []*node.Node{sharedNode("unbound", "6.6.1", "")})
	require.Len(t, locs, 1)
}

func TestSharedVariantExactLegacyFallbackAfterRemoval(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	old := sharedNode("builder", "6.6.1", "")
	id, _ := jfsNodeVariantID("tpl", old)
	rows := []models.TemplateReplica{{NodeID: old.ID(), TemplateVariantID: id}}
	require.Len(t, jfsRedoCleanupLocators("tpl", rows, []*node.Node{sharedNode("peer", "6.6.1", "")}), 1)
	require.Empty(t, jfsRedoCleanupLocators("tpl", rows, []*node.Node{sharedNode("peer", "6.6.2", "")}))
	saved := redoTemplateInUse
	t.Cleanup(func() { redoTemplateInUse = saved })
	redoTemplateInUse = func(context.Context, string, string) (bool, error) { return true, nil }
	for _, backend := range []string{"jfs", "cubestor"} {
		err := prepareRedoTemplateReplicas(context.Background(), "tpl", "cubebox", rows, []*node.Node{sharedNode("peer", "6.6.1", "T")}, backend)
		require.ErrorIs(t, err, ErrTemplateInUse)
	}
}

func BenchmarkSharedVariantRedoSelection(b *testing.B) {
	nodes := make([]*node.Node, 512)
	rows := make([]models.TemplateReplica, len(nodes))
	for i := range nodes {
		mt := fmt.Sprintf("group-%d", i)
		n := sharedNode(fmt.Sprintf("node-%d", i), "6.6.2", mt)
		nodes[i] = n
		rows[len(nodes)-1-i] = models.TemplateReplica{NodeID: n.ID(), TemplateVariantID: fmt.Sprintf("tpl-hf1-%016x", i), OriginMachineType: mt, OriginHostFactsJSON: nodemeta.RestoreMatchFactsJSON(n.HostFacts)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(jfsRedoCleanupLocators("tpl", rows, nodes)) != len(rows) {
			b.Fatal("incomplete cleanup plan")
		}
	}
}
