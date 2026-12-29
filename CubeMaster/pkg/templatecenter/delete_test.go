// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"gorm.io/gorm"
)

func TestDeleteTemplateWithTargetsAllowsJobOnlyCleanup(t *testing.T) {
	origReplicaCleanup := runReplicaCleanup
	origArtifactCleanup := runArtifactCleanup
	origMetadataCleanup := runMetadataCleanup
	origJobCleanup := runTemplateJobCleanup
	t.Cleanup(func() {
		runReplicaCleanup = origReplicaCleanup
		runArtifactCleanup = origArtifactCleanup
		runMetadataCleanup = origMetadataCleanup
		runTemplateJobCleanup = origJobCleanup
	})

	var replicaCalled, artifactCalled, metadataCalled, jobCalled bool
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		replicaCalled = true
		// v4: locators are deduplicated by (NodeID|NodeIP); SnapshotPath is
		// no longer part of the identity or the cleanup payload.
		if len(locators) != 1 || locators[0].NodeIP != "10.0.0.8" {
			t.Fatalf("unexpected locators: %+v", locators)
		}
		// v5: SnapshotPath / Objects no longer exist on templateCleanupLocator —
		// cubelet is the sole authority and resolves both from its local
		// catalog. The locator now contains only (NodeID, NodeIP).
		return nil
	}
	runArtifactCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		artifactCalled = true
		if targets == nil {
			t.Fatal("expected cleanup targets")
		}
		if _, ok := targets.ArtifactIDs["artifact-1"]; !ok {
			t.Fatalf("artifact locator missing: %+v", targets.ArtifactIDs)
		}
		if targets.InstanceType != cubeboxv1.InstanceType_cubebox.String() {
			t.Fatalf("unexpected instance type: %s", targets.InstanceType)
		}
		return nil
	}
	runMetadataCleanup = func(ctx context.Context, templateID string) error {
		metadataCalled = true
		return nil
	}
	runTemplateJobCleanup = func(ctx context.Context, templateID string) error {
		jobCalled = true
		return nil
	}

	err := deleteTemplateWithTargets(context.Background(), "tpl-job-only", &templateCleanupTargets{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Jobs: []models.TemplateImageJob{
			{
				TemplateID:   "tpl-job-only",
				NodeIP:       "10.0.0.8",
				SnapshotPath: "/tmp/snap",
				ArtifactID:   "artifact-1",
			},
		},
		Locators: []templateCleanupLocator{
			{NodeIP: "10.0.0.8"},
		},
		ArtifactIDs: map[string]struct{}{"artifact-1": {}},
	}, DeleteTemplateOptions{})
	if err != nil {
		t.Fatalf("deleteTemplateWithTargets failed: %v", err)
	}
	if !replicaCalled || !artifactCalled || !metadataCalled || !jobCalled {
		t.Fatalf("expected all cleanup stages to run, got replica=%v artifact=%v metadata=%v job=%v", replicaCalled, artifactCalled, metadataCalled, jobCalled)
	}
}

func TestDeleteTemplateWithTargetsRejectsActiveJobs(t *testing.T) {
	err := deleteTemplateWithTargets(context.Background(), "tpl-active", &templateCleanupTargets{
		Jobs: []models.TemplateImageJob{
			{TemplateID: "tpl-active", Status: JobStatusPending},
		},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if !errors.Is(err, ErrTemplateAttemptInProgress) {
		t.Fatalf("expected ErrTemplateAttemptInProgress, got %v", err)
	}
}

func TestDeleteTemplateWithTargetsRejectsPendingDefinitionBuild(t *testing.T) {
	err := deleteTemplateWithTargets(context.Background(), "tpl-pending", &templateCleanupTargets{
		Definition:   &models.TemplateDefinition{TemplateID: "tpl-pending", Status: StatusPending},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if !errors.Is(err, ErrTemplateAttemptInProgress) {
		t.Fatalf("expected ErrTemplateAttemptInProgress for pending definition, got %v", err)
	}
}

func TestDeleteTemplateWithTargetsRejectsMissingCleanupLocator(t *testing.T) {
	// v4: a job that points at a host (node id / ip) but has no resolvable
	// locator entry must be rejected so we never silently drop cubelet-side
	// artifacts. SnapshotPath is no longer authoritative; node identity is.
	err := deleteTemplateWithTargets(context.Background(), "tpl-missing-locator", &templateCleanupTargets{
		Jobs: []models.TemplateImageJob{
			{TemplateID: "tpl-missing-locator", Status: JobStatusFailed, NodeID: "node-a"},
		},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if !errors.Is(err, ErrTemplateCleanupLocatorMissing) {
		t.Fatalf("expected ErrTemplateCleanupLocatorMissing, got %v", err)
	}
}

func TestDeleteTemplateWithTargetsAllowsOrphanedJobCleanup(t *testing.T) {
	// v4: a job with no NodeID/NodeIP is an orphaned record with nothing to
	// clean up on any cubelet. Deletion should succeed without a locator.
	origReplicaCleanup := runReplicaCleanup
	origArtifactCleanup := runArtifactCleanup
	origMetadataCleanup := runMetadataCleanup
	origJobCleanup := runTemplateJobCleanup
	t.Cleanup(func() {
		runReplicaCleanup = origReplicaCleanup
		runArtifactCleanup = origArtifactCleanup
		runMetadataCleanup = origMetadataCleanup
		runTemplateJobCleanup = origJobCleanup
	})

	var metadataCalled, jobCalled bool
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		if len(locators) != 0 {
			t.Fatalf("expected no locators for orphaned job, got %+v", locators)
		}
		return nil
	}
	runArtifactCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		return nil
	}
	runMetadataCleanup = func(ctx context.Context, templateID string) error {
		metadataCalled = true
		return nil
	}
	runTemplateJobCleanup = func(ctx context.Context, templateID string) error {
		jobCalled = true
		return nil
	}

	err := deleteTemplateWithTargets(context.Background(), "tpl-orphaned-job", &templateCleanupTargets{
		Jobs: []models.TemplateImageJob{
			// No NodeID, NodeIP, SnapshotPath, or ArtifactID — purely orphaned.
			{TemplateID: "tpl-orphaned-job", Status: JobStatusFailed},
		},
		ArtifactIDs:  map[string]struct{}{},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if err != nil {
		t.Fatalf("orphaned job cleanup should succeed, got: %v", err)
	}
	if !metadataCalled || !jobCalled {
		t.Fatalf("expected metadata and job cleanup to run, got metadata=%v job=%v", metadataCalled, jobCalled)
	}
}

func TestDeleteTemplateWithTargetsBroadcastsAfterMetadataCleanup(t *testing.T) {
	origPublish := publishTemplateCacheInvalidated
	t.Cleanup(func() { publishTemplateCacheInvalidated = origPublish })

	t.Run("success publishes once", func(t *testing.T) {
		rec := stubDeleteFlow(t, false)
		var published []string
		publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
			published = append(published, templateID)
		}
		err := deleteTemplateWithTargets(context.Background(), "tpl-broadcast", &templateCleanupTargets{
			Definition: &models.TemplateDefinition{TemplateID: "tpl-broadcast", Status: StatusReady},
		}, DeleteTemplateOptions{})
		if err != nil {
			t.Fatalf("deleteTemplateWithTargets failed: %v", err)
		}
		if !rec.stages["metadata"] {
			t.Fatal("expected metadata cleanup to run")
		}
		if len(published) != 1 || published[0] != "tpl-broadcast" {
			t.Fatalf("expected one broadcast for tpl-broadcast, got %v", published)
		}
	})

	t.Run("metadata failure does not publish", func(t *testing.T) {
		_ = stubDeleteFlow(t, false)
		var published []string
		publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
			published = append(published, templateID)
		}
		runMetadataCleanup = func(context.Context, string) error {
			return errors.New("metadata delete failed")
		}
		err := deleteTemplateWithTargets(context.Background(), "tpl-broadcast-fail", &templateCleanupTargets{
			Definition: &models.TemplateDefinition{TemplateID: "tpl-broadcast-fail", Status: StatusReady},
		}, DeleteTemplateOptions{})
		if err == nil {
			t.Fatal("expected metadata cleanup error")
		}
		if len(published) != 0 {
			t.Fatalf("failed delete must not broadcast, got %v", published)
		}
	})

	t.Run("in-use rejection does not publish", func(t *testing.T) {
		_ = stubDeleteFlow(t, true)
		var published []string
		publishTemplateCacheInvalidated = func(_ context.Context, templateID string) {
			published = append(published, templateID)
		}
		err := deleteTemplateWithTargets(context.Background(), "tpl-broadcast-inuse", &templateCleanupTargets{
			Definition: &models.TemplateDefinition{TemplateID: "tpl-broadcast-inuse", Status: StatusReady},
		}, DeleteTemplateOptions{})
		if !errors.Is(err, ErrTemplateInUse) {
			t.Fatalf("expected ErrTemplateInUse, got %v", err)
		}
		if len(published) != 0 {
			t.Fatalf("in-use rejection must not broadcast, got %v", published)
		}
	})
}

func TestDeleteTemplateWithTargetsAllowsArtifactOnlyCleanupWithoutLocator(t *testing.T) {
	origReplicaCleanup := runReplicaCleanup
	origArtifactCleanup := runArtifactCleanup
	origMetadataCleanup := runMetadataCleanup
	origJobCleanup := runTemplateJobCleanup
	t.Cleanup(func() {
		runReplicaCleanup = origReplicaCleanup
		runArtifactCleanup = origArtifactCleanup
		runMetadataCleanup = origMetadataCleanup
		runTemplateJobCleanup = origJobCleanup
	})

	var artifactCalled, metadataCalled, jobCalled bool
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		if len(locators) != 0 {
			t.Fatalf("expected no locators, got %+v", locators)
		}
		return nil
	}
	runArtifactCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		artifactCalled = true
		if targets == nil {
			t.Fatal("expected cleanup targets")
		}
		if _, ok := targets.ArtifactIDs["artifact-only"]; !ok {
			t.Fatalf("expected artifact cleanup target, got %+v", targets.ArtifactIDs)
		}
		return nil
	}
	runMetadataCleanup = func(ctx context.Context, templateID string) error {
		metadataCalled = true
		return nil
	}
	runTemplateJobCleanup = func(ctx context.Context, templateID string) error {
		jobCalled = true
		return nil
	}

	err := deleteTemplateWithTargets(context.Background(), "tpl-artifact-only", &templateCleanupTargets{
		Jobs: []models.TemplateImageJob{
			{TemplateID: "tpl-artifact-only", Status: JobStatusFailed, ArtifactID: "artifact-only"},
		},
		ArtifactIDs:  map[string]struct{}{"artifact-only": {}},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if err != nil {
		t.Fatalf("deleteTemplateWithTargets failed: %v", err)
	}
	if !artifactCalled || !metadataCalled || !jobCalled {
		t.Fatalf("expected artifact/metadata/job cleanup to run, got artifact=%v metadata=%v job=%v", artifactCalled, metadataCalled, jobCalled)
	}
}

func TestDeleteTemplateWithTargetsPreservesJobsAfterPartialFailure(t *testing.T) {
	origReplicaCleanup := runReplicaCleanup
	origArtifactCleanup := runArtifactCleanup
	origMetadataCleanup := runMetadataCleanup
	origJobCleanup := runTemplateJobCleanup
	t.Cleanup(func() {
		runReplicaCleanup = origReplicaCleanup
		runArtifactCleanup = origArtifactCleanup
		runMetadataCleanup = origMetadataCleanup
		runTemplateJobCleanup = origJobCleanup
	})

	replicaErr := errors.New("cubelet temporarily unavailable")
	var metadataCalled, jobCalled, invalidated bool
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		return replicaErr
	}
	runArtifactCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		return nil
	}
	runMetadataCleanup = func(ctx context.Context, templateID string) error {
		metadataCalled = true
		return nil
	}
	runTemplateJobCleanup = func(ctx context.Context, templateID string) error {
		jobCalled = true
		return nil
	}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {
		invalidated = true
	})

	err := deleteTemplateWithTargets(context.Background(), "tpl-partial", &templateCleanupTargets{
		Jobs:         []models.TemplateImageJob{{TemplateID: "tpl-partial"}},
		Locators:     []templateCleanupLocator{{NodeIP: "10.0.0.8"}},
		ArtifactIDs:  map[string]struct{}{},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if !errors.Is(err, replicaErr) {
		t.Fatalf("expected replica cleanup error, got %v", err)
	}
	if metadataCalled {
		t.Fatal("metadata cleanup should not run after partial failure")
	}
	if jobCalled {
		t.Fatal("job cleanup should be skipped so locator metadata can be retried")
	}
	if invalidated {
		t.Fatal("cache should remain intact after partial failure")
	}
}

func TestDeleteTemplateWithTargetsPreservesMetadataAfterArtifactFailure(t *testing.T) {
	origReplicaCleanup := runReplicaCleanup
	origArtifactCleanup := runArtifactCleanup
	origMetadataCleanup := runMetadataCleanup
	origJobCleanup := runTemplateJobCleanup
	t.Cleanup(func() {
		runReplicaCleanup = origReplicaCleanup
		runArtifactCleanup = origArtifactCleanup
		runMetadataCleanup = origMetadataCleanup
		runTemplateJobCleanup = origJobCleanup
	})

	artifactErr := errors.New("artifact delete failed")
	var metadataCalled, jobCalled, invalidated bool
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		return nil
	}
	runArtifactCleanup = func(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
		return artifactErr
	}
	runMetadataCleanup = func(ctx context.Context, templateID string) error {
		metadataCalled = true
		return nil
	}
	runTemplateJobCleanup = func(ctx context.Context, templateID string) error {
		jobCalled = true
		return nil
	}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(invalidateTemplateCaches, func(templateID string) {
		invalidated = true
	})

	err := deleteTemplateWithTargets(context.Background(), "tpl-artifact-failure", &templateCleanupTargets{
		Jobs:         []models.TemplateImageJob{{TemplateID: "tpl-artifact-failure", ArtifactID: "artifact-1"}},
		ArtifactIDs:  map[string]struct{}{"artifact-1": {}},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
	}, DeleteTemplateOptions{})
	if !errors.Is(err, artifactErr) {
		t.Fatalf("expected artifact cleanup error, got %v", err)
	}
	if metadataCalled {
		t.Fatal("metadata cleanup should not run after artifact cleanup failure")
	}
	if jobCalled {
		t.Fatal("job cleanup should be skipped after artifact cleanup failure")
	}
	if invalidated {
		t.Fatal("cache should remain intact after artifact cleanup failure")
	}
}

// stubDeferringCleanup stubs reachability, tombstones and RPCs; the returned
// maps record marks and RPC calls per node.
func stubDeferringCleanup(t *testing.T, tombstones map[string]bool, markErr error) (marked, rpcs map[string]int) {
	marked, rpcs, _ = stubDeferringCleanupFull(t, tombstones, markErr, nil, nil)
	return marked, rpcs
}

// stubDeferringCleanupFull also stubs flag clearing; rpcErrs maps an address to
// the cubelet error it returns, and clearErr fails every flag clear.
func stubDeferringCleanupFull(t *testing.T, tombstones map[string]bool, markErr error, rpcErrs map[string]error, clearErr error) (marked, rpcs, cleared map[string]int) {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	now := time.Now()
	patches.ApplyFunc(localcache.UnreachableSince, func(id string) (time.Time, bool) {
		switch id {
		case "gone":
			return now.Add(-placementAbsenceGrace - time.Minute), true
		case "recent":
			return now.Add(-time.Minute), true
		default:
			return time.Time{}, false
		}
	})

	origMark, origClear := markReplicaCleanupRequired, clearReplicaCleanupRequired
	origCleanup, origAddr := cleanupTemplateOnCubelet, getCubeletAddrForDelete
	t.Cleanup(func() {
		markReplicaCleanupRequired, clearReplicaCleanupRequired = origMark, origClear
		cleanupTemplateOnCubelet, getCubeletAddrForDelete = origCleanup, origAddr
	})
	marked, rpcs, cleared = map[string]int{}, map[string]int{}, map[string]int{}
	markReplicaCleanupRequired = func(_ context.Context, _ string, l templateCleanupLocator) (bool, error) {
		if markErr != nil {
			return false, markErr
		}
		if !tombstones[l.NodeID] {
			return false, nil
		}
		marked[l.NodeID]++
		return true, nil
	}
	clearReplicaCleanupRequired = func(_ context.Context, _ string, l templateCleanupLocator) error {
		if clearErr != nil {
			return clearErr
		}
		cleared[l.NodeID]++
		return nil
	}
	getCubeletAddrForDelete = func(ip string) string { return ip }
	cleanupTemplateOnCubelet = func(_ context.Context, addr string, _ *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
		rpcs[addr]++
		return &cubeboxv1.CleanupTemplateResponse{}, rpcErrs[addr]
	}
	return marked, rpcs, cleared
}

// A redo flag on a node that confirmed cleanup must be cleared so metadata
// cleanup deletes the row; tombstoned and failing nodes keep theirs.
func TestCleanupDeferringUnreachableClearsFlagOnlyWhenConfirmed(t *testing.T) {
	rpcErr := errors.New("connection refused")
	_, rpcs, cleared := stubDeferringCleanupFull(t, map[string]bool{"gone": true},
		nil, map[string]error{"10.0.0.4": rpcErr}, nil)
	err := cleanupTemplateReplicasDeferringUnreachable(context.Background(), "tpl-1", []templateCleanupLocator{
		{NodeID: "gone", NodeIP: "10.0.0.1"},
		{NodeID: "healthy", NodeIP: "10.0.0.3"},
		{NodeID: "broken", NodeIP: "10.0.0.4"},
		{NodeID: "after", NodeIP: "10.0.0.5"},
	}, "")
	if !errors.Is(err, rpcErr) {
		t.Fatalf("a failed RPC must fail the cleanup, got %v", err)
	}
	if rpcs["10.0.0.5"] != 1 {
		t.Fatalf("a failing node must not stop later nodes: %v", rpcs)
	}
	if cleared["healthy"] != 1 || cleared["after"] != 1 || cleared["gone"] != 0 || cleared["broken"] != 0 {
		t.Fatalf("only confirmed nodes may clear the flag: %v", cleared)
	}
}

// An already-gone template on the node counts as confirmed cleanup.
func TestCleanupDeferringUnreachableClearsFlagOnIgnorableNotFound(t *testing.T) {
	_, _, cleared := stubDeferringCleanupFull(t, nil, nil,
		map[string]error{"10.0.0.3": errors.New("snapshot path not found")}, nil)
	err := cleanupTemplateReplicasDeferringUnreachable(context.Background(), "tpl-1",
		[]templateCleanupLocator{{NodeID: "healthy", NodeIP: "10.0.0.3"}}, "")
	if err != nil || cleared["healthy"] != 1 {
		t.Fatalf("not-found must count as confirmed: err=%v cleared=%v", err, cleared)
	}
}

func TestCleanupDeferringUnreachableFailsWhenFlagClearFails(t *testing.T) {
	clearErr := errors.New("db down")
	_, _, _ = stubDeferringCleanupFull(t, nil, nil, nil, clearErr)
	err := cleanupTemplateReplicasDeferringUnreachable(context.Background(), "tpl-1",
		[]templateCleanupLocator{{NodeID: "healthy", NodeIP: "10.0.0.3"}}, "")
	if !errors.Is(err, clearErr) {
		t.Fatalf("want flag-clear error, got %v", err)
	}
}

func TestCleanupTemplateReplicasWithLocatorsNeverSkips(t *testing.T) {
	_, rpcs := stubDeferringCleanup(t, map[string]bool{"gone": true}, nil)
	err := cleanupTemplateReplicasWithLocators(context.Background(), "tpl-1",
		[]templateCleanupLocator{{NodeID: "gone", NodeIP: "10.0.0.1"}}, "")
	if err != nil || rpcs["10.0.0.1"] != 1 {
		t.Fatalf("the shared cleanup must keep nil meaning 'node confirmed': err=%v rpcs=%v", err, rpcs)
	}
}

func TestCleanupDeferringUnreachableTombstonesOnlyLongUnreachableNodes(t *testing.T) {
	marked, rpcs := stubDeferringCleanup(t, map[string]bool{"gone": true, "recent": true, "healthy": true}, nil)
	locators := []templateCleanupLocator{
		{NodeID: "gone", NodeIP: "10.0.0.1"},
		{NodeID: "recent", NodeIP: "10.0.0.2"},
		{NodeID: "healthy", NodeIP: "10.0.0.3"},
	}
	if err := cleanupTemplateReplicasDeferringUnreachable(context.Background(), "tpl-1", locators, ""); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if marked["gone"] != 1 || marked["recent"] != 0 || marked["healthy"] != 0 {
		t.Fatalf("only the node past grace is tombstoned: %v", marked)
	}
	if rpcs["10.0.0.1"] != 0 || rpcs["10.0.0.2"] != 1 || rpcs["10.0.0.3"] != 1 {
		t.Fatalf("unexpected RPC calls: %v", rpcs)
	}
}

// Without a replica row nothing records the pending node-side cleanup, so the
// locator must still be called rather than silently dropped.
func TestCleanupDeferringUnreachableFailsClosedWithoutReplicaRow(t *testing.T) {
	_, rpcs := stubDeferringCleanup(t, nil, nil)
	err := cleanupTemplateReplicasDeferringUnreachable(context.Background(), "tpl-1",
		[]templateCleanupLocator{{NodeID: "gone", NodeIP: "10.0.0.1"}}, "")
	if err != nil || rpcs["10.0.0.1"] != 1 {
		t.Fatalf("a locator without a replica row must still be cleaned: err=%v rpcs=%v", err, rpcs)
	}
}

// A tombstone that cannot be persisted must abort the delete before any RPC.
func TestCleanupDeferringUnreachableAbortsWhenTombstoneFails(t *testing.T) {
	markErr := errors.New("db down")
	_, rpcs := stubDeferringCleanup(t, map[string]bool{"gone": true, "healthy": true}, markErr)
	err := cleanupTemplateReplicasDeferringUnreachable(context.Background(), "tpl-1", []templateCleanupLocator{
		{NodeID: "healthy", NodeIP: "10.0.0.3"},
		{NodeID: "gone", NodeIP: "10.0.0.1"},
	}, "")
	if !errors.Is(err, markErr) {
		t.Fatalf("want tombstone error, got %v", err)
	}
	if len(rpcs) != 0 {
		t.Fatalf("no RPC may run once the tombstone failed: %v", rpcs)
	}
}

func TestCleanupTemplateReplicasWithLocatorsIgnoresNotFound(t *testing.T) {
	origCleanupTemplateOnCubelet := cleanupTemplateOnCubelet
	origGetCubeletAddrForDelete := getCubeletAddrForDelete
	t.Cleanup(func() {
		cleanupTemplateOnCubelet = origCleanupTemplateOnCubelet
		getCubeletAddrForDelete = origGetCubeletAddrForDelete
	})

	getCubeletAddrForDelete = func(hostIP string) string { return hostIP + ":9000" }
	cleanupTemplateOnCubelet = func(ctx context.Context, calleeEp string, req *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
		// v4: master must not send Objects or SnapshotPath. Cubelet derives
		// both from its local catalog (with deterministic fallback).
		if got := req.GetObjects(); len(got) != 0 {
			t.Fatalf("v4: cleanup request must not carry Objects; got %d", len(got))
		}
		if got := req.GetSnapshotPath(); got != "" {
			t.Fatalf("v4: cleanup request must not carry SnapshotPath; got %q", got)
		}
		if got := req.GetBackend(); got != "" {
			t.Fatalf("empty cleanup must not inject backend; got %q", got)
		}
		return &cubeboxv1.CleanupTemplateResponse{
			Ret: &errorcodev1.Ret{
				RetCode: errorcodev1.ErrorCode_Unknown,
				RetMsg:  "snapshot path not found",
			},
		}, nil
	}

	if err := cleanupTemplateReplicasWithLocators(context.Background(), "tpl-1", []templateCleanupLocator{{NodeIP: "10.0.0.8"}}, ""); err != nil {
		t.Fatalf("expected not-found cleanup to be ignored, got %v", err)
	}
}

func TestCleanupTemplateReplicasWithLocatorsForwardsPinnedBackend(t *testing.T) {
	origCleanupTemplateOnCubelet := cleanupTemplateOnCubelet
	origGetCubeletAddrForDelete := getCubeletAddrForDelete
	t.Cleanup(func() {
		cleanupTemplateOnCubelet = origCleanupTemplateOnCubelet
		getCubeletAddrForDelete = origGetCubeletAddrForDelete
	})

	getCubeletAddrForDelete = func(hostIP string) string { return hostIP + ":9000" }
	gotBackend := ""
	cleanupTemplateOnCubelet = func(ctx context.Context, calleeEp string, req *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
		gotBackend = req.GetBackend()
		return &cubeboxv1.CleanupTemplateResponse{
			Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		}, nil
	}

	if err := cleanupTemplateReplicasWithLocators(context.Background(), "tpl-jfs", []templateCleanupLocator{{NodeIP: "10.0.0.8"}}, "jfs"); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if gotBackend != "jfs" {
		t.Fatalf("cleanup backend=%q, want jfs", gotBackend)
	}
	if err := cleanupTemplateReplicasWithLocators(context.Background(), "tpl-s3", []templateCleanupLocator{{NodeIP: "10.0.0.8"}}, "s3"); err != nil {
		t.Fatalf("removed s3 cleanup: %v", err)
	}
	if gotBackend != "" {
		t.Fatalf("removed s3 backend must stay empty on cleanup, got %q", gotBackend)
	}
	if err := cleanupTemplateReplicasWithLocators(context.Background(), "tpl-legacy", []templateCleanupLocator{{NodeIP: "10.0.0.8"}}, "cubecow"); err != nil {
		t.Fatalf("legacy cleanup: %v", err)
	}
	if gotBackend != "" {
		t.Fatalf("historical cubecow must stay empty on cleanup, got %q", gotBackend)
	}
}

func TestCleanupTemplateReplicasUsesPhysicalJFSVariantID(t *testing.T) {
	origCleanupTemplateOnCubelet := cleanupTemplateOnCubelet
	origGetCubeletAddrForDelete := getCubeletAddrForDelete
	t.Cleanup(func() {
		cleanupTemplateOnCubelet = origCleanupTemplateOnCubelet
		getCubeletAddrForDelete = origGetCubeletAddrForDelete
	})

	getCubeletAddrForDelete = func(hostIP string) string { return hostIP + ":9000" }
	gotID := ""
	cleanupTemplateOnCubelet = func(_ context.Context, _ string, req *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
		gotID = req.GetTemplateID()
		return &cubeboxv1.CleanupTemplateResponse{
			Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		}, nil
	}
	err := cleanupTemplateReplicasWithLocators(context.Background(), "tpl-a", []templateCleanupLocator{{
		NodeIP:            "10.0.0.8",
		TemplateVariantID: "tpl-a-hf1-deadbeef",
	}}, "jfs")
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if gotID != "tpl-a-hf1-deadbeef" {
		t.Fatalf("cleanup template id=%q, want physical variant", gotID)
	}
}

func TestIsIgnorableTemplateCleanupMessage(t *testing.T) {
	cases := []string{
		"snapshot path not found",
		"snapshot path does not exist",
		"no such file or directory",
	}
	for _, tc := range cases {
		if !isIgnorableTemplateCleanupMessage(tc) {
			t.Fatalf("expected %q to be ignorable", tc)
		}
	}
	if isIgnorableTemplateCleanupMessage("permission denied") {
		t.Fatal("permission denied should not be ignored")
	}
	if isIgnorableTemplateCleanupMessage("node not found") {
		t.Fatal("node not found should not be ignored")
	}
}

func TestIsIgnorableTemplateCleanupError(t *testing.T) {
	if !isIgnorableTemplateCleanupError(errors.New("snapshot path not found")) {
		t.Fatal("snapshot path not found should be ignored")
	}
	if isIgnorableTemplateCleanupError(errors.New("rpc timeout")) {
		t.Fatal("rpc timeout should not be ignored")
	}
}

func TestIsIgnorableArtifactDeleteMessage(t *testing.T) {
	if !isIgnorableArtifactDeleteMessage("image not found") {
		t.Fatal("image not found should be ignored")
	}
	if !isIgnorableArtifactDeleteMessage("no such image") {
		t.Fatal("no such image should be ignored")
	}
	if isIgnorableArtifactDeleteMessage("node not found") {
		t.Fatal("node not found should not be ignored")
	}
}

func TestDeleteTemplateDelegatesTombstonedSnapshot(t *testing.T) {
	oldDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = oldDB }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusDeleted}, nil
	})
	delegated := false
	patches.ApplyFunc(DeleteSnapshot, func(ctx context.Context, requestID, snapshotID, instanceType string) (*sandboxtypes.TemplateImageJobInfo, error) {
		delegated = true
		if snapshotID != "snap-tomb" {
			t.Fatalf("snapshotID = %q", snapshotID)
		}
		return &sandboxtypes.TemplateImageJobInfo{Status: JobStatusReady}, nil
	})
	origReplica := runReplicaCleanup
	t.Cleanup(func() { runReplicaCleanup = origReplica })
	runReplicaCleanup = func(ctx context.Context, templateID string, locators []templateCleanupLocator, _ string) error {
		t.Fatal("must not physically clean a snapshot via DeleteTemplate")
		return nil
	}

	if err := DeleteTemplate(context.Background(), "snap-tomb", "cubebox"); err != nil {
		t.Fatalf("DeleteTemplate: %v", err)
	}
	if !delegated {
		t.Fatal("expected DeleteSnapshot")
	}
}

func TestIsIgnorableArtifactDeleteError(t *testing.T) {
	if !isIgnorableArtifactDeleteError(errors.New("image does not exist")) {
		t.Fatal("image does not exist should be ignored")
	}
	if isIgnorableArtifactDeleteError(errors.New("registry not found for node")) {
		t.Fatal("generic not found should not be ignored")
	}
}
