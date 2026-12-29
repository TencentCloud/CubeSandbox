// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestTemplateRequestCacheReturnsClone(t *testing.T) {
	templateDefinitionCache.Flush()
	templateID := "tpl-cache-test"
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:      templateID,
			constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		},
		Labels: map[string]string{"k": "v"},
	}
	if err := setTemplateRequestCache(templateID, req); err != nil {
		t.Fatalf("setTemplateRequestCache failed: %v", err)
	}

	cached, hit, err := getCachedTemplateRequest(templateID)
	if err != nil {
		t.Fatalf("getCachedTemplateRequest failed: %v", err)
	}
	if !hit {
		t.Fatal("expected cache hit")
	}
	cached.Labels["k"] = "changed"

	cachedAgain, hit, err := getCachedTemplateRequest(templateID)
	if err != nil {
		t.Fatalf("getCachedTemplateRequest second read failed: %v", err)
	}
	if !hit {
		t.Fatal("expected cache hit on second read")
	}
	if got := cachedAgain.Labels["k"]; got != "v" {
		t.Fatalf("cache should return an isolated clone, got %q", got)
	}
}

func TestTemplateLocalityCacheReturnsCopy(t *testing.T) {
	templateLocalityReadyCache.Flush()
	templateID := "tpl-locality-test"
	setTemplateLocalityCache(templateID, []ReplicaStatus{
		{NodeID: "node-a", Status: ReplicaStatusReady},
		{NodeID: "node-b", Status: ReplicaStatusFailed},
	})

	replicas, hit := getCachedTemplateLocality(templateID)
	if !hit {
		t.Fatal("expected locality cache hit")
	}
	if len(replicas) != 1 {
		t.Fatalf("expected only ready replicas to be cached, got %d", len(replicas))
	}
	replicas[0].NodeID = "mutated"

	replicasAgain, hit := getCachedTemplateLocality(templateID)
	if !hit {
		t.Fatal("expected locality cache hit on second read")
	}
	if got := replicasAgain[0].NodeID; got != "node-a" {
		t.Fatalf("expected cached locality copy to remain unchanged, got %q", got)
	}
}

func TestInvalidateTemplateCachesClearsTemplateCaches(t *testing.T) {
	flushTemplateCachesForTest()
	t.Cleanup(flushTemplateCachesForTest)

	templateID := "tpl-invalidate-test"
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:      templateID,
			constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		},
	}
	if err := setTemplateRequestCache(templateID, req); err != nil {
		t.Fatalf("setTemplateRequestCache failed: %v", err)
	}
	setTemplateLocalityCache(templateID, []ReplicaStatus{{NodeID: "node-a", Status: ReplicaStatusReady}})
	setTemplateKindCache(templateID, TemplateKindSnapshot)
	templateCommitCompatCache.Set(templateID, templateCommitCompatMeta{committed: true}, time.Minute)
	setTemplateInfoCache(templateID, &TemplateInfo{TemplateID: templateID, Status: StatusReady})
	setTemplateListCache([]TemplateInfo{{TemplateID: templateID, Status: StatusReady}})
	localcache.RegisterTemplateReplica(templateID, "node-a", 1)

	if _, hit, err := getCachedTemplateRequest(templateID); err != nil || !hit {
		t.Fatalf("expected request cache hit before invalidation, hit=%v err=%v", hit, err)
	}
	if _, hit := getCachedTemplateLocality(templateID); !hit {
		t.Fatal("expected locality cache hit before invalidation")
	}
	if _, hit := getCachedTemplateKind(templateID); !hit {
		t.Fatal("expected kind cache hit before invalidation")
	}
	if _, ok := templateCommitCompatCache.Get(templateID); !ok {
		t.Fatal("expected commit compat cache hit before invalidation")
	}
	if _, hit := getCachedTemplateInfo(templateID); !hit {
		t.Fatal("expected info cache hit before invalidation")
	}
	if _, hit := getCachedTemplateList(); !hit {
		t.Fatal("expected list cache hit before invalidation")
	}
	if localcache.GetImageStateByNode(templateID, "node-a") == nil {
		t.Fatal("expected image state before invalidation")
	}

	invalidateTemplateCaches(templateID)

	if _, hit, err := getCachedTemplateRequest(templateID); err != nil || hit {
		t.Fatalf("expected request cache miss after invalidation, hit=%v err=%v", hit, err)
	}
	if _, hit := getCachedTemplateLocality(templateID); hit {
		t.Fatal("expected locality cache miss after invalidation")
	}
	if _, hit := getCachedTemplateKind(templateID); hit {
		t.Fatal("expected kind cache miss after invalidation")
	}
	if _, ok := templateCommitCompatCache.Get(templateID); ok {
		t.Fatal("expected commit compat cache miss after invalidation")
	}
	if _, hit := getCachedTemplateInfo(templateID); hit {
		t.Fatal("expected info cache miss after invalidation")
	}
	if _, hit := getCachedTemplateList(); hit {
		t.Fatal("expected list cache miss after invalidation")
	}
	if localcache.GetImageStateByNode(templateID, "node-a") != nil {
		t.Fatal("expected image state cleared after invalidation")
	}
}

func TestTemplateKindCacheRoundTrip(t *testing.T) {
	templateKindCache.Flush()
	templateID := "tpl-kind-cache-test"

	if _, hit := getCachedTemplateKind(templateID); hit {
		t.Fatal("expected kind cache miss before set")
	}

	setTemplateKindCache(templateID, TemplateKindSnapshot)
	kind, hit := getCachedTemplateKind(templateID)
	if !hit {
		t.Fatal("expected kind cache hit after set")
	}
	if kind != TemplateKindSnapshot {
		t.Fatalf("expected kind %q, got %q", TemplateKindSnapshot, kind)
	}

	setTemplateKindCache("", "ignored")
	if _, hit := getCachedTemplateKind(""); hit {
		t.Fatal("expected miss for empty key")
	}
}

func TestTemplateWriteLockClearsConcurrentReadRefill(t *testing.T) {
	templateDefinitionCache.Flush()
	templateLocalityReadyCache.Flush()

	templateID := "tpl-lock-race-test"
	readerReady := make(chan struct{})
	releaseReader := make(chan struct{})
	readerErr := make(chan error, 1)
	writerErr := make(chan error, 1)

	go func() {
		readerErr <- withTemplateReadLock(templateID, func() error {
			close(readerReady)
			<-releaseReader

			req := &types.CreateCubeSandboxReq{
				Annotations: map[string]string{
					constants.CubeAnnotationAppSnapshotTemplateID:      templateID,
					constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
				},
			}
			if err := setTemplateRequestCache(templateID, req); err != nil {
				return err
			}
			setTemplateLocalityCache(templateID, []ReplicaStatus{
				{NodeID: "node-a", Status: ReplicaStatusReady},
			})
			return nil
		})
	}()

	<-readerReady

	go func() {
		writerErr <- withTemplateWriteLock(templateID, func() error {
			invalidateTemplateCaches(templateID)
			return nil
		})
	}()

	close(releaseReader)

	if err := <-readerErr; err != nil {
		t.Fatalf("reader refill failed: %v", err)
	}
	if err := <-writerErr; err != nil {
		t.Fatalf("writer invalidation failed: %v", err)
	}

	if _, hit, err := getCachedTemplateRequest(templateID); err != nil {
		t.Fatalf("getCachedTemplateRequest failed after write lock invalidation: %v", err)
	} else if hit {
		t.Fatal("expected template request cache miss after concurrent delete invalidation")
	}
	if _, hit := getCachedTemplateLocality(templateID); hit {
		t.Fatal("expected locality cache miss after concurrent delete invalidation")
	}
}

func TestTemplateCacheTTLDefaultAndOverride(t *testing.T) {
	t.Cleanup(flushTemplateCachesForTest)

	t.Run("fallback when config not loaded", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(config.GetConfig, func() *config.Config { return nil })
		if got := templateCacheTTL(); got != time.Minute {
			t.Fatalf("expected 1m fallback TTL, got %v", got)
		}
	})

	t.Run("configured override", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(config.GetConfig, func() *config.Config {
			return &config.Config{Common: &config.CommonConf{TemplateCacheTTL: 37 * time.Second}}
		})
		if got := templateCacheTTL(); got != 37*time.Second {
			t.Fatalf("expected configured TTL 37s, got %v", got)
		}
	})
}

func TestTemplateCacheSetTTLJitterBounds(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{TemplateCacheTTL: time.Minute}}
	})
	for i := 0; i < 100; i++ {
		got := templateCacheSetTTL()
		if got < 54*time.Second || got > 66*time.Second {
			t.Fatalf("jittered TTL %v outside [54s, 66s]", got)
		}
	}
}

func TestGetTemplateRequestWarmsKindCache(t *testing.T) {
	flushTemplateCachesForTest()
	t.Cleanup(flushTemplateCachesForTest)
	const templateID = "tpl-warm-kind"
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(_ context.Context, id string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{
			SnapshotID:  id,
			Status:      StatusReady,
			Backend:     "xfs",
			RequestJSON: `{"annotations":{"cube.master.appsnapshot.template.id":"tpl-warm-kind"}}`,
		}, nil
	})

	req, err := GetTemplateRequest(context.Background(), templateID)
	if err != nil {
		t.Fatalf("GetTemplateRequest failed: %v", err)
	}
	if req == nil {
		t.Fatal("GetTemplateRequest returned nil request")
	}
	kind, hit := getCachedTemplateKind(templateID)
	if !hit || kind != TemplateKindSnapshot {
		t.Fatalf("kind cache hit=%v kind=%q, want snapshot", hit, kind)
	}
}

func TestTemplateCacheRefreshIntervalClamp(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{TemplateCacheTTL: 10 * time.Minute}}
	})
	if got := templateCacheRefreshInterval(); got != 30*time.Second {
		t.Fatalf("large TTL refresh interval = %v, want 30s cap", got)
	}
	patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{TemplateCacheTTL: time.Second}}
	})
	if got := templateCacheRefreshInterval(); got != 5*time.Second {
		t.Fatalf("small TTL refresh interval = %v, want 5s floor", got)
	}
}

func flushTemplateCachesForTest() {
	templateDefinitionCache.Flush()
	templateLocalityReadyCache.Flush()
	templateKindCache.Flush()
	templateCommitCompatCache.Flush()
	templateInfoCache.Flush()
	templateListCache.Flush()
}

func TestRefreshTemplateQueryCachesDropsDeletedInfo(t *testing.T) {
	flushTemplateCachesForTest()
	t.Cleanup(flushTemplateCachesForTest)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(isReady, func() bool { return true })
	patches.ApplyFunc(listTemplatesFromDB, func(context.Context) ([]TemplateInfo, error) {
		return nil, nil
	})
	patches.ApplyFunc(getTemplateInfoFromDB, func(_ context.Context, id string) (*TemplateInfo, error) {
		if id == "tpl-gone" {
			return nil, ErrTemplateNotFound
		}
		return &TemplateInfo{TemplateID: id, Status: StatusReady, DisplayName: "refreshed"}, nil
	})

	setTemplateInfoCache("tpl-gone", &TemplateInfo{TemplateID: "tpl-gone", Status: StatusReady})
	setTemplateInfoCache("tpl-alive", &TemplateInfo{TemplateID: "tpl-alive", Status: StatusReady, DisplayName: "old"})

	refreshTemplateQueryCaches(context.Background())

	if _, hit := getCachedTemplateInfo("tpl-gone"); hit {
		t.Fatal("deleted template info cache entry must be dropped by refresh")
	}
	alive, hit := getCachedTemplateInfo("tpl-alive")
	if !hit || alive.DisplayName != "refreshed" {
		t.Fatalf("alive info entry hit=%v display=%q, want refreshed", hit, alive.DisplayName)
	}
}
