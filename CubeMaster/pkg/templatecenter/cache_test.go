// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/gomodule/redigo/redis"
	"github.com/pressly/goose/v3/lock"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type aliasStreamSQLiteDriver struct {
	db *gorm.DB
}

func (d aliasStreamSQLiteDriver) Name() string { return "alias_stream_sqlite_test" }

func (d aliasStreamSQLiteDriver) Open(context.Context, dao.Config) (*sql.DB, *gorm.DB, error) {
	raw, err := d.db.DB()
	return raw, d.db, err
}

func (aliasStreamSQLiteDriver) SessionLocker(dao.Config) lock.SessionLocker { return nil }

func TestTemplateCacheInitStreamInvalidatesAliases(t *testing.T) {
	const helperEnv = "CUBEMASTER_ALIAS_STREAM_INIT_HELPER"
	role := os.Getenv(helperEnv)
	if role != "writer" && role != "reader" {
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTemplateCacheInitStreamInvalidatesAliases$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), helperEnv+"=writer")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("common: {http_port: 8089}\nlog: {level: error}\n"), 0o600))
	t.Setenv("CUBE_MASTER_CONFIG_PATH", configPath)
	cfg, err := config.Init()
	require.NoError(t, err)
	cfg.Common.TemplateCacheTTL = time.Minute
	dbPath := os.Getenv("CUBEMASTER_ALIAS_STREAM_DB")
	redisAddr := os.Getenv("CUBEMASTER_ALIAS_STREAM_REDIS")
	readyPath := os.Getenv("CUBEMASTER_ALIAS_STREAM_READY")
	var server *miniredis.Miniredis
	if role == "writer" {
		server = miniredis.RunT(t)
		redisAddr = server.Addr()
		dbPath = filepath.Join(t.TempDir(), "aliases.db")
		readyPath = filepath.Join(t.TempDir(), "reader-ready")
	}
	cfg.RedisConf = &config.RedisConf{Nodes: redisAddr, MaxActive: 8, MaxIdle: 2, MaxRetry: 1, IdleTimeout: 30}
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	raw, err := db.DB()
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	require.NoError(t, db.Exec("PRAGMA busy_timeout = 5000").Error)
	const targetID, displacedID, unrelatedID = "tpl-stream-target", "tpl-stream-displaced", "tpl-stream-unrelated"
	if role == "writer" {
		require.NoError(t, db.AutoMigrate(&models.TemplateDefinition{}, &models.TemplateReplica{}, &models.TemplateImageJob{}, &models.SnapshotRecord{}))
		require.NoError(t, db.Exec("ALTER TABLE t_cube_template_definition ADD COLUMN alias_key TEXT GENERATED ALWAYS AS (CASE WHEN kind = 'template' AND display_name <> '' THEN display_name ELSE NULL END) VIRTUAL").Error)
		require.NoError(t, db.Exec("CREATE UNIQUE INDEX test_template_alias_key ON t_cube_template_definition(alias_key)").Error)
		for id, alias := range map[string]string{targetID: "", displacedID: "transferred-alias", unrelatedID: "unrelated-alias"} {
			require.NoError(t, db.Create(&models.TemplateDefinition{
				TemplateID: id, Kind: TemplateKindTemplate, Status: StatusReady,
				DisplayName: alias, RequestJSON: "{}",
			}).Error)
		}
		insertCreateJob(t, db, displacedID, "job-stream-create", "transferred-alias")
		require.NoError(t, db.Create(&models.TemplateImageJob{
			TemplateID: targetID, JobID: "job-stream-redo", RequestID: "req-stream-redo",
			Operation: JobOperationRedo, Status: JobStatusReady, RequestJSON: "{}",
		}).Error)
	}
	driver := aliasStreamSQLiteDriver{db: db}
	dao.Register(driver)
	_, err = dao.Open(context.Background(), dao.Config{Driver: driver.Name()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dao.Close()) })
	cfg.InstanceDBConfig = &config.DBConfig{Driver: driver.Name(), Addr: "sqlite-test"}
	localcache.ResetNodeCacheForTest()
	localcache.RegisterNodeLoader(func(context.Context) ([]*node.Node, error) { return nil, nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, localcache.Init(ctx))
	require.NoError(t, InitForTemplateCenter(ctx))

	const probeOrigin, probeNode = "alias-stream-readiness-probe", "probe-node"
	const readerDoneProbe = "tpl-stream-probe-reader-done"
	streamKey := rediskey.SandboxRouteEvents()
	publishProbe := func(id string) {
		_, err := wrapredis.GetRedis().Do("XADD", streamKey, "*", "event_type", "template_cache_invalidate",
			"template_id", id, "origin", probeOrigin)
		require.NoError(t, err)
	}
	probeID := "tpl-stream-probe-" + role
	setTemplateInfoCache(probeID, &TemplateInfo{TemplateID: probeID})
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, hit := getCachedTemplateInfo(probeID); !hit {
			break
		}
		require.True(t, time.Now().Before(deadline), "consumer must clear the readiness probe")
		publishProbe(probeID)
		time.Sleep(10 * time.Millisecond)
	}
	localcache.RegisterTemplateReplica(probeID+"-done", probeNode, 1)
	publishProbe(probeID + "-done")
	require.Eventually(t, func() bool {
		return localcache.GetImageStateByNode(probeID+"-done", probeNode) == nil
	}, 5*time.Second, time.Millisecond, "the final probe must finish invalidation before warming caches")

	warmCaches := func() {
		for _, id := range []string{targetID, displacedID, unrelatedID} {
			_, err := GetTemplateInfo(context.Background(), id)
			require.NoError(t, err)
			_, err = GetTemplateRequest(context.Background(), id)
			require.NoError(t, err)
			requireAliasCacheHit(t, id, true)
		}
		_, err := ListTemplates(context.Background())
		require.NoError(t, err)
		_, listHit := getCachedTemplateList()
		require.True(t, listHit)
	}
	if role == "writer" {
		localcache.RegisterTemplateReplica(readerDoneProbe, probeNode, 1)
		readerCtx, cancelReader := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelReader()
		cmd := exec.CommandContext(readerCtx, os.Args[0], "-test.run=^TestTemplateCacheInitStreamInvalidatesAliases$", "-test.timeout=18s")
		cmd.Env = append(os.Environ(), helperEnv+"=reader", "CUBEMASTER_ALIAS_STREAM_DB="+dbPath,
			"CUBEMASTER_ALIAS_STREAM_REDIS="+redisAddr, "CUBEMASTER_ALIAS_STREAM_READY="+readyPath)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		require.NoError(t, cmd.Start())
		waited := false
		t.Cleanup(func() {
			cancelReader()
			if !waited {
				_ = cmd.Wait()
				t.Log(output.String())
			}
		})
		require.Eventually(t, func() bool {
			_, err := os.Stat(readyPath)
			return err == nil && localcache.GetImageStateByNode(readerDoneProbe, probeNode) == nil
		}, 8*time.Second, time.Millisecond, "reader must warm its caches and both consumers must finish the probes")
		warmCaches()
		require.NoError(t, SetTemplateAlias(context.Background(), targetID, "transferred-alias"))
		requireAliasCacheHit(t, targetID, false)
		requireAliasCacheHit(t, displacedID, false)
		requireAliasCacheHit(t, unrelatedID, true)
		_, listHit := getCachedTemplateList()
		require.False(t, listHit)
		err = cmd.Wait()
		waited = true
		require.NoError(t, err, "%s", output.String())
		entries, err := server.Stream(streamKey)
		require.NoError(t, err)
		require.Never(t, func() bool {
			current, err := server.Stream(streamKey)
			return err != nil || len(current) != len(entries)
		}, 250*time.Millisecond, 5*time.Millisecond, "consumed invalidations must not be echoed")
		eventIDs := make([]string, 0, 3)
		probeCounts := make(map[string]int)
		for _, entry := range entries {
			require.Zero(t, len(entry.Values)%2)
			fields := make(map[string]string, len(entry.Values)/2)
			for i := 0; i < len(entry.Values); i += 2 {
				fields[entry.Values[i]] = entry.Values[i+1]
			}
			require.Equal(t, "template_cache_invalidate", fields["event_type"])
			require.NotContains(t, fields, "displaced_template_id")
			if fields["origin"] == probeOrigin {
				probeCounts[fields["template_id"]]++
				continue
			}
			eventIDs = append(eventIDs, fields["template_id"])
		}
		require.Len(t, probeCounts, 4)
		for _, peer := range []string{"writer", "reader"} {
			require.Positive(t, probeCounts["tpl-stream-probe-"+peer])
			require.Equal(t, 1, probeCounts["tpl-stream-probe-"+peer+"-done"])
		}
		require.ElementsMatch(t, []string{targetID, displacedID, "tpl-reader-marker"}, eventIDs)
		for jobID, want := range map[string]string{"job-stream-create": "", "job-stream-redo": "transferred-alias"} {
			var job models.TemplateImageJob
			require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
			require.Equal(t, want, aliasFromRequestJSON(job.RequestJSON))
		}
		return
	}

	warmCaches()
	require.NoError(t, os.WriteFile(readyPath, []byte("ready"), 0o600))
	require.Eventually(t, func() bool {
		_, targetInfo := getCachedTemplateInfo(targetID)
		_, displacedInfo := getCachedTemplateInfo(displacedID)
		_, targetRequest, targetErr := getCachedTemplateRequest(targetID)
		_, displacedRequest, displacedErr := getCachedTemplateRequest(displacedID)
		_, list := getCachedTemplateList()
		return !targetInfo && !displacedInfo && !targetRequest && !displacedRequest && !list && targetErr == nil && displacedErr == nil
	}, 5*time.Second, time.Millisecond)
	requireAliasCacheHit(t, targetID, false)
	requireAliasCacheHit(t, displacedID, false)
	requireAliasCacheHit(t, unrelatedID, true)
	for id, want := range map[string]string{targetID: "transferred-alias", displacedID: ""} {
		info, err := GetTemplateInfo(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, want, info.DisplayName)
		req, err := GetTemplateRequest(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, want, req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias])
	}
	infos, err := ListTemplates(context.Background())
	require.NoError(t, err)
	require.Len(t, infos, 3)
	for _, info := range infos {
		if info.TemplateID == targetID {
			require.Equal(t, "transferred-alias", info.DisplayName)
		}
		if info.TemplateID == displacedID {
			require.Empty(t, info.DisplayName)
		}
	}
	localcache.PublishTemplateCacheInvalidate(context.Background(), "tpl-reader-marker")
	require.Eventually(t, func() bool {
		entries, err := redis.Values(wrapredis.GetRedis().Do("XRANGE", streamKey, "-", "+"))
		if err != nil {
			return false
		}
		for _, rawEntry := range entries {
			entry, err := redis.Values(rawEntry, nil)
			if err != nil || len(entry) != 2 {
				continue
			}
			fields, err := redis.StringMap(entry[1], nil)
			if err == nil && fields["template_id"] == "tpl-reader-marker" {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "reader publisher must drain before the process exits")
}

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

func seedAliasCaches(t *testing.T, ids ...string) {
	t.Helper()
	infos := make([]TemplateInfo, 0, len(ids))
	for _, id := range ids {
		info := TemplateInfo{TemplateID: id, DisplayName: "cached-alias"}
		setTemplateInfoCache(id, &info)
		setTemplateKindCache(id, TemplateKindTemplate)
		require.NoError(t, setTemplateRequestCache(id, &types.CreateCubeSandboxReq{
			Annotations: map[string]string{constants.CubeAnnotationAppSnapshotTemplateAlias: "cached-alias"},
		}))
		infos = append(infos, info)
	}
	setTemplateListCache(infos)
}

func requireAliasCacheHit(t *testing.T, id string, want bool) {
	t.Helper()
	_, infoHit := getCachedTemplateInfo(id)
	require.Equal(t, want, infoHit, "info cache for %s", id)
	_, requestHit, err := getCachedTemplateRequest(id)
	require.NoError(t, err)
	require.Equal(t, want, requestHit, "request cache for %s", id)
	_, kindHit := getCachedTemplateKind(id)
	require.Equal(t, want, kindHit, "kind cache for %s", id)
}

func TestTemplateAliasMutationPublishesDistinctIDsAfterLocalInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		target    string
		displaced string
		want      []string
	}{
		{name: "empty target", displaced: "tpl-old"},
		{name: "whitespace target", target: " \t", displaced: "tpl-old"},
		{name: "empty displaced", target: "tpl-new", want: []string{"tpl-new"}},
		{name: "same ID", target: "tpl-new", displaced: "tpl-new", want: []string{"tpl-new"}},
		{name: "trimmed same ID", target: " tpl-new ", displaced: "\ttpl-new ", want: []string{"tpl-new"}},
		{name: "distinct IDs", target: " tpl-new ", displaced: " tpl-old ", want: []string{"tpl-new", "tpl-old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flushTemplateCachesForTest()
			t.Cleanup(flushTemplateCachesForTest)
			seedAliasCaches(t, "tpl-new", "tpl-old", "tpl-unrelated")
			original := publishTemplateCacheInvalidated
			t.Cleanup(func() { publishTemplateCacheInvalidated = original })
			var published []string
			publishTemplateCacheInvalidated = func(_ context.Context, id string) {
				for _, invalidatedID := range tc.want {
					requireAliasCacheHit(t, invalidatedID, false)
				}
				_, hit := getCachedTemplateList()
				require.False(t, hit, "all local invalidations must finish before the first publish")
				published = append(published, id)
			}
			invalidateTemplateAliasMutationCaches(tc.target, tc.displaced)
			require.Equal(t, tc.want, published)
			requireAliasCacheHit(t, "tpl-unrelated", true)
			if len(tc.want) == 0 {
				requireAliasCacheHit(t, "tpl-new", true)
				requireAliasCacheHit(t, "tpl-old", true)
				_, hit := getCachedTemplateList()
				require.True(t, hit)
			} else if len(tc.want) == 1 {
				requireAliasCacheHit(t, "tpl-old", true)
			}
		})
	}
}
