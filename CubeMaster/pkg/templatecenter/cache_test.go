// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/gomodule/redigo/redis"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

type fakeTemplateRedis struct {
	mu      sync.Mutex
	values  map[string][]byte
	ttls    map[string]int64
	gets    int
	sets    int
	dels    int
	failGet bool
}

func newFakeTemplateRedis(t *testing.T) *fakeTemplateRedis {
	t.Helper()
	fake := &fakeTemplateRedis{
		values: make(map[string][]byte),
		ttls:   make(map[string]int64),
	}
	prev := templateRedisDoFn
	templateRedisDoFn = fake.do
	t.Cleanup(func() { templateRedisDoFn = prev })
	return fake
}

func (f *fakeTemplateRedis) do(cmd string, args ...interface{}) (interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.ToUpper(cmd) {
	case "GET":
		f.gets++
		if f.failGet {
			return nil, errors.New("redis connection refused")
		}
		key, _ := args[0].(string)
		val, ok := f.values[key]
		if !ok {
			return nil, redis.ErrNil
		}
		return append([]byte(nil), val...), nil
	case "SET":
		f.sets++
		key, _ := args[0].(string)
		val, _ := args[1].([]byte)
		f.values[key] = append([]byte(nil), val...)
		if len(args) >= 4 && strings.EqualFold(args[2].(string), "EX") {
			if sec, ok := args[3].(int64); ok {
				f.ttls[key] = sec
			}
		}
		return "OK", nil
	case "DEL":
		f.dels++
		key, _ := args[0].(string)
		delete(f.values, key)
		delete(f.ttls, key)
		return int64(1), nil
	default:
		return nil, errors.New("unsupported command: " + cmd)
	}
}

func newCacheTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.TemplateDefinition{}, &models.TemplateReplica{}); err != nil {
		t.Fatalf("migrate sqlite: %v", err)
	}
	prev := store.db
	store.db = db
	t.Cleanup(func() { store.db = prev })
	return db
}

func TestTemplateFetchGroupCoalescesConcurrentCalls(t *testing.T) {
	group := &templateFetchGroup{calls: make(map[string]*templateFetchCall)}
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	const workers = 4
	results := make([]interface{}, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)

	// Start the leader first so the in-flight entry is guaranteed to exist
	// before followers enter Do.
	go func() {
		defer wg.Done()
		results[0], errs[0] = group.Do(context.Background(), "tpl-coalesce", func() (interface{}, error) {
			runs.Add(1)
			close(started)
			<-release
			return "loaded", nil
		})
	}()
	<-started

	var followersReady sync.WaitGroup
	followersReady.Add(workers - 1)
	for i := 1; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			followersReady.Done()
			results[idx], errs[idx] = group.Do(context.Background(), "tpl-coalesce", func() (interface{}, error) {
				runs.Add(1)
				return "unexpected", nil
			})
		}()
	}
	followersReady.Wait()
	// Give followers a moment to acquire group.mu and park on <-call.done.
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("expected 1 underlying call while in flight, got %d", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || results[i] != "loaded" {
			t.Fatalf("worker %d got (%v, %v), want (loaded, nil)", i, results[i], errs[i])
		}
	}

	// Next call after completion must hit the loader again (no process-local cache).
	if _, err := group.Do(context.Background(), "tpl-coalesce", func() (interface{}, error) {
		runs.Add(1)
		return "fresh", nil
	}); err != nil {
		t.Fatalf("second Do failed: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("expected second sequential call to hit loader directly, got %d runs", got)
	}
}

func TestTemplateWriteLockSerializesConcurrentRead(t *testing.T) {
	templateID := "tpl-lock-race-test"
	readerReady := make(chan struct{})
	releaseReader := make(chan struct{})
	writerDone := make(chan struct{})
	var readerFinished atomic.Bool

	go func() {
		_ = withTemplateReadLock(templateID, func() error {
			close(readerReady)
			<-releaseReader
			readerFinished.Store(true)
			return nil
		})
	}()

	<-readerReady
	go func() {
		_ = withTemplateWriteLock(templateID, func() error {
			if !readerFinished.Load() {
				t.Error("write lock ran before active read lock released")
			}
			close(writerDone)
			return nil
		})
	}()

	close(releaseReader)
	<-writerDone
}

func TestRedisResolvedTemplateCacheHitMissAndInvalidate(t *testing.T) {
	db := newCacheTestDB(t)
	fake := newFakeTemplateRedis(t)

	templateID := "tpl-redis-shared"
	storedJSON, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:      templateID,
			constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		},
	})
	if err != nil {
		t.Fatalf("marshal stored request: %v", err)
	}
	if err := db.Table(constants.TemplateDefinitionTableName).Create(&models.TemplateDefinition{
		TemplateID:     templateID,
		Kind:           TemplateKindTemplate,
		Status:         StatusReady,
		DisplayName:    "alias-v1",
		StorageBackend: constants.SnapshotBackendXFS,
		RequestJSON:    string(storedJSON),
	}).Error; err != nil {
		t.Fatalf("seed definition: %v", err)
	}

	// First call misses Redis, reads DB, and populates Redis with default TTL.
	req1, kind1, err := GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil {
		t.Fatalf("first GetTemplateRequestAndKind failed: %v", err)
	}
	if kind1 != TemplateKindTemplate || req1.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] != "alias-v1" {
		t.Fatalf("unexpected first result: kind=%q alias=%q", kind1, req1.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias])
	}
	if fake.sets != 1 {
		t.Fatalf("expected 1 Redis SET after miss, got %d", fake.sets)
	}
	key := rediskey.TemplateResolved(templateID)
	if gotTTL := fake.ttls[key]; gotTTL != int64(defaultTemplateRedisCacheTTL/time.Second) {
		t.Fatalf("redis TTL = %d, want %d", gotTTL, int64(defaultTemplateRedisCacheTTL/time.Second))
	}

	// Second call hits Redis directly without touching DB (verified by updating
	// the DB row directly behind the cache).
	if err := db.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", templateID).
		Update("display_name", "alias-v2").Error; err != nil {
		t.Fatalf("raw db update: %v", err)
	}
	req2, kind2, err := GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil {
		t.Fatalf("second GetTemplateRequestAndKind failed: %v", err)
	}
	if kind2 != TemplateKindTemplate || req2.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] != "alias-v1" {
		t.Fatalf("expected Redis cache hit with alias-v1, got kind=%q alias=%q", kind2, req2.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias])
	}
	if req1.RequestID == req2.RequestID {
		t.Fatalf("Redis cache hit must still hydrate a fresh RequestID, got duplicate %q", req2.RequestID)
	}

	// GetTemplateKind also serves from the shared Redis entry.
	if kind, err := GetTemplateKind(context.Background(), templateID); err != nil || kind != TemplateKindTemplate {
		t.Fatalf("GetTemplateKind from Redis = (%q, %v), want (%q, nil)", kind, err, TemplateKindTemplate)
	}

	// Write path invalidates Redis so the next read observes alias-v2 immediately.
	if err := updateDefinitionFields(context.Background(), templateID, map[string]any{"display_name": "alias-v2"}); err != nil {
		t.Fatalf("updateDefinitionFields failed: %v", err)
	}
	req3, _, err := GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil {
		t.Fatalf("third GetTemplateRequestAndKind failed: %v", err)
	}
	if got := req3.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]; got != "alias-v2" {
		t.Fatalf("expected alias-v2 after invalidation, got %q", got)
	}
}

func TestRedisResolvedTemplateCacheGracefulFallbackOnErrors(t *testing.T) {
	db := newCacheTestDB(t)
	fake := newFakeTemplateRedis(t)
	fake.failGet = true

	templateID := "tpl-redis-fallback"
	storedJSON, _ := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{Annotations: map[string]string{}})
	if err := db.Table(constants.TemplateDefinitionTableName).Create(&models.TemplateDefinition{
		TemplateID:     templateID,
		Kind:           TemplateKindTemplate,
		Status:         StatusReady,
		DisplayName:    "fallback-alias",
		StorageBackend: constants.SnapshotBackendXFS,
		RequestJSON:    string(storedJSON),
	}).Error; err != nil {
		t.Fatalf("seed definition: %v", err)
	}

	req, kind, err := GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil {
		t.Fatalf("GetTemplateRequestAndKind must fall back to DB on Redis error: %v", err)
	}
	if kind != TemplateKindTemplate || req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] != "fallback-alias" {
		t.Fatalf("unexpected fallback result: kind=%q alias=%q", kind, req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias])
	}

	// Corrupt JSON in Redis must also fall back cleanly to DB.
	fake.failGet = false
	fake.values[rediskey.TemplateResolved(templateID)] = []byte("{not-json")
	req, kind, err = GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil || kind != TemplateKindTemplate || req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] != "fallback-alias" {
		t.Fatalf("corrupt Redis payload must fall back to DB, got (%v, %q, %v)", req, kind, err)
	}
}

func TestRedisReadyReplicasCacheAndLocalCacheHealing(t *testing.T) {
	_ = newCacheTestDB(t)
	fake := newFakeTemplateRedis(t)

	templateID := "tpl-redis-locality"
	t.Cleanup(func() { localcache.InvalidateImageState(templateID) })

	if err := UpsertReplica(context.Background(), templateID, "cubebox", ReplicaStatus{
		NodeID: "node-ready",
		NodeIP: "10.0.0.1",
		Status: ReplicaStatusReady,
	}); err != nil {
		t.Fatalf("upsert ready replica: %v", err)
	}
	if err := UpsertReplica(context.Background(), templateID, "cubebox", ReplicaStatus{
		NodeID:          "node-tombstoned",
		NodeIP:          "10.0.0.2",
		Status:          ReplicaStatusReady,
		CleanupRequired: true,
	}); err != nil {
		t.Fatalf("upsert tombstoned replica: %v", err)
	}

	// First load misses Redis, queries DB, and caches only the clean READY replica.
	entries, err := loadSchedulableReplicas(context.Background(), templateID)
	if err != nil {
		t.Fatalf("loadSchedulableReplicas failed: %v", err)
	}
	if len(entries) != 1 || entries[0].NodeID != "node-ready" {
		t.Fatalf("expected [node-ready], got %+v", entries)
	}
	if fake.sets != 1 {
		t.Fatalf("expected 1 Redis SET for ready replicas, got %d", fake.sets)
	}

	// Seed a stale registration for node-tombstoned in localcache (simulating a
	// peer CubeMaster that hasn't evicted it yet) and verify sync heals it.
	localcache.RegisterTemplateReplica(templateID, "node-tombstoned", 1)
	nodes := node.NodeList{
		&node.Node{InsID: "node-ready", IP: "10.0.0.1", Healthy: true},
		&node.Node{InsID: "node-tombstoned", IP: "10.0.0.2", Healthy: true},
	}
	if !syncAndMatchHealthyReplicas(templateID, nodes, entries) {
		t.Fatal("expected healthy node-ready to match")
	}
	if localcache.GetImageStateByNode(templateID, "node-ready") == nil {
		t.Fatal("expected node-ready to be registered in localcache")
	}
	if localcache.GetImageStateByNode(templateID, "node-tombstoned") != nil {
		t.Fatal("expected stale node-tombstoned to be evicted from localcache")
	}

	// Mutating a replica via UpsertReplica must invalidate the Redis key so the
	// next load reloads from DB.
	if err := UpsertReplica(context.Background(), templateID, "cubebox", ReplicaStatus{
		NodeID:          "node-ready",
		NodeIP:          "10.0.0.1",
		Status:          ReplicaStatusReady,
		CleanupRequired: true,
	}); err != nil {
		t.Fatalf("tombstone node-ready: %v", err)
	}
	entriesAfter, err := loadSchedulableReplicas(context.Background(), templateID)
	if err != nil {
		t.Fatalf("loadSchedulableReplicas after tombstone failed: %v", err)
	}
	if len(entriesAfter) != 0 {
		t.Fatalf("expected 0 schedulable replicas after tombstone, got %+v", entriesAfter)
	}
}

func TestGetTemplateRequestAndKindReadsDirectFromDBWithoutCache(t *testing.T) {
	prevRedis := templateRedisDoFn
	templateRedisDoFn = func(string, ...interface{}) (interface{}, error) {
		return nil, errTemplateRedisUnavailable
	}
	t.Cleanup(func() { templateRedisDoFn = prevRedis })

	templateID := "tpl-direct-db"
	storedJSON, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:      templateID,
			constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		},
	})
	if err != nil {
		t.Fatalf("marshal stored request: %v", err)
	}

	var snapshotQueries, defQueries int
	currentAlias := "alias-v1"
	deleted := false

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(getSnapshotRecord, func(ctx context.Context, id string) (*models.SnapshotRecord, error) {
		snapshotQueries++
		return nil, ErrSnapshotNotFound
	})
	patches.ApplyFunc(GetDefinition, func(ctx context.Context, id string) (*models.TemplateDefinition, error) {
		defQueries++
		if deleted {
			return nil, ErrTemplateNotFound
		}
		return &models.TemplateDefinition{
			TemplateID:     id,
			Kind:           TemplateKindTemplate,
			DisplayName:    currentAlias,
			StorageBackend: constants.SnapshotBackendXFS,
			RequestJSON:    string(storedJSON),
		}, nil
	})

	req1, kind1, err := GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil {
		t.Fatalf("first GetTemplateRequestAndKind failed: %v", err)
	}
	if kind1 != TemplateKindTemplate {
		t.Fatalf("kind1 = %q, want %q", kind1, TemplateKindTemplate)
	}
	if got := req1.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]; got != "alias-v1" {
		t.Fatalf("alias1 = %q, want alias-v1", got)
	}
	if snapshotQueries != 0 {
		t.Fatalf("tpl- ID must skip snapshot table lookup, got %d queries", snapshotQueries)
	}

	// Updating DB state is immediately visible on the next read.
	currentAlias = "alias-v2"
	req2, _, err := GetTemplateRequestAndKind(context.Background(), templateID)
	if err != nil {
		t.Fatalf("second GetTemplateRequestAndKind failed: %v", err)
	}
	if got := req2.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]; got != "alias-v2" {
		t.Fatalf("alias2 = %q, want alias-v2", got)
	}

	// Deleting DB row is immediately observed without stale cache hits.
	deleted = true
	if _, _, err := GetTemplateRequestAndKind(context.Background(), templateID); !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("expected ErrTemplateNotFound after delete, got %v", err)
	}
	if defQueries != 3 {
		t.Fatalf("expected 3 direct DB reads, got %d", defQueries)
	}
}
