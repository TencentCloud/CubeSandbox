// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/pressly/goose/v3/lock"
	"github.com/stretchr/testify/require"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/migrate"
)

const (
	sandboxSpecMySQLDSNEnv  = "CUBEMASTER_SANDBOXSPEC_TEST_MYSQL_DSN"
	sandboxSpecDockerReqEnv = "CUBEMASTER_REQUIRE_DOCKER_TESTS"
	sandboxSpecMySQLImage   = "mysql"
	sandboxSpecMySQLTag     = "8.0"
	sandboxSpecProbeTimeout = 90 * time.Second
)

type sandboxSpecMySQLLocker struct {
	name    string
	timeout int
}

func (l *sandboxSpecMySQLLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", l.name, l.timeout).Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return fmt.Errorf("failed to acquire test lock %q (got=%v valid=%v)", l.name, got.Int64, got.Valid)
	}
	return nil
}

func (l *sandboxSpecMySQLLocker) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "DO RELEASE_LOCK(?)", l.name)
	return err
}

var _ lock.SessionLocker = (*sandboxSpecMySQLLocker)(nil)

func requireSandboxSpecDocker(t *testing.T, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	v := os.Getenv(sandboxSpecDockerReqEnv)
	ci := os.Getenv("CI")
	if v == "1" || strings.EqualFold(v, "true") || ci == "true" || ci == "1" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

// newMigratedMySQLTestDB starts a throwaway MySQL container (or uses
// CUBEMASTER_SANDBOXSPEC_TEST_MYSQL_DSN), applies every goose migration, and
// wires the store to the resulting schema so uniqueness behaviour is verified
// against the production MySQL dialect rather than SQLite.
func newMigratedMySQLTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Docker-backed MySQL test in short mode")
	}
	var dsn string
	teardown := func() {}
	if envDSN := os.Getenv(sandboxSpecMySQLDSNEnv); envDSN != "" {
		dsn = envDSN
	} else {
		pool, err := dockertest.NewPool("")
		if err != nil {
			requireSandboxSpecDocker(t, "dockertest not available (%v); set %s", err, sandboxSpecMySQLDSNEnv)
		}
		if err := pool.Client.Ping(); err != nil {
			requireSandboxSpecDocker(t, "docker daemon not reachable (%v); set %s", err, sandboxSpecMySQLDSNEnv)
		}
		resource, err := pool.RunWithOptions(&dockertest.RunOptions{
			Repository: sandboxSpecMySQLImage,
			Tag:        sandboxSpecMySQLTag,
			Env: []string{
				"MYSQL_ROOT_PASSWORD=root",
				"MYSQL_DATABASE=cube_test",
			},
		}, func(hostConfig *docker.HostConfig) {
			hostConfig.AutoRemove = true
			hostConfig.RestartPolicy = docker.RestartPolicy{Name: "no"}
		})
		if err != nil {
			requireSandboxSpecDocker(t, "could not start mysql container (%v); set %s", err, sandboxSpecMySQLDSNEnv)
		}
		port := resource.GetPort("3306/tcp")
		dsn = fmt.Sprintf(
			"root:root@tcp(127.0.0.1:%s)/cube_test?charset=utf8mb4&parseTime=true&loc=Local&timeout=5s&readTimeout=5s&writeTimeout=5s",
			port,
		)
		pool.MaxWait = sandboxSpecProbeTimeout
		if err := pool.Retry(func() error {
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				return err
			}
			defer db.Close()
			return db.Ping()
		}); err != nil {
			_ = pool.Purge(resource)
			t.Fatalf("mysql container never became reachable: %v", err)
		}
		teardown = func() { _ = pool.Purge(resource) }
	}

	sqlDB, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	locker := &sandboxSpecMySQLLocker{name: "cubemaster_sandboxspec_name_migrate", timeout: 30}
	require.NoError(t, migrate.Run(ctx, sqlDB, "mysql", locker))

	gormDB, err := gorm.Open(gormmysql.New(gormmysql.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if raw, cerr := gormDB.DB(); cerr == nil {
			_ = raw.Close()
		}
		teardown()
	})

	previous := getDB()
	t.Cleanup(func() {
		dbMu.Lock()
		db = previous
		dbMu.Unlock()
	})
	require.NoError(t, Init(gormDB))
	return gormDB
}

func namedReq(templateID, name string) *sandboxtypes.CreateCubeSandboxReq {
	return &sandboxtypes.CreateCubeSandboxReq{
		Request:      &sandboxtypes.Request{},
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: templateID,
		},
		Name: name,
	}
}

func TestNameConflictRejectedByUniqueIndexMySQL(t *testing.T) {
	testDB := newMigratedMySQLTestDB(t)
	ctx := context.Background()

	// First live holder wins.
	require.NoError(t, Put(ctx, "sb-first", namedReq("tpl-first", "dup"),
		PutOptions{HostID: "node-first", HostIP: "10.0.0.1"}))

	// A second sandbox claiming the same name must fail with ErrSandboxNameInUse
	// AND must not overwrite the first owner's row. MySQL's INSERT ... ON
	// DUPLICATE KEY UPDATE would silently rewrite the smoke row here.
	err := Put(ctx, "sb-second", namedReq("tpl-second", "dup"),
		PutOptions{HostID: "node-second", HostIP: "10.0.0.2"})
	require.ErrorIs(t, err, ErrSandboxNameInUse)

	var first models.SandboxSpec
	require.NoError(t, testDB.Where("sandbox_id = ?", "sb-first").First(&first).Error)
	require.Equal(t, "tpl-first", first.TemplateID)
	require.Equal(t, "node-first", first.HostID)
	require.NotNil(t, first.Name)
	require.Equal(t, "dup", *first.Name)

	_, err = Get(ctx, "sb-second")
	require.ErrorIs(t, err, ErrSandboxSpecNotFound)

	// Refreshing the same sandbox (including an identical-payload replay whose
	// MySQL UPDATE reports 0 rows changed) must keep working.
	createdAt := first.CreatedAt
	require.NoError(t, Put(ctx, "sb-first", namedReq("tpl-first", "dup"),
		PutOptions{HostID: "node-first", HostIP: "10.0.0.1"}))
	require.NoError(t, Put(ctx, "sb-first", namedReq("tpl-first-v2", "dup"),
		PutOptions{HostID: "node-first-2", HostIP: "10.0.0.3"}))

	var refreshed models.SandboxSpec
	require.NoError(t, testDB.Where("sandbox_id = ?", "sb-first").First(&refreshed).Error)
	require.Equal(t, "tpl-first-v2", refreshed.TemplateID)
	require.Equal(t, "node-first-2", refreshed.HostID)
	require.NotNil(t, refreshed.Name)
	require.Equal(t, "dup", *refreshed.Name)
	require.True(t, refreshed.CreatedAt.Equal(createdAt), "created_at must survive the update path")

	// Soft delete releases the name for immediate reuse on MySQL too.
	require.NoError(t, Delete(ctx, "sb-first"))
	require.NoError(t, Put(ctx, "sb-recreated", namedReq("tpl-recreated", "dup"), PutOptions{}))
	owner, err := GetByName(ctx, "dup")
	require.NoError(t, err)
	require.Equal(t, "sb-recreated", owner.SandboxID)

	// Concurrent same-name creates: exactly one winner, one conflict, and the
	// winner's row stays intact.
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"sb-race-a", "sb-race-b"} {
		go func(id string) {
			<-start
			results <- Put(ctx, id, namedReq("tpl-race", "race-name"), PutOptions{})
		}(id)
	}
	close(start)
	var okCount, conflictCount int
	for i := 0; i < 2; i++ {
		switch err := <-results; {
		case err == nil:
			okCount++
		case errors.Is(err, ErrSandboxNameInUse):
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent Put error: %v", err)
		}
	}
	require.Equal(t, 1, okCount)
	require.Equal(t, 1, conflictCount)
	raceOwner, err := GetByName(ctx, "race-name")
	require.NoError(t, err)
	var raceRow models.SandboxSpec
	require.NoError(t, testDB.Where("sandbox_id = ?", raceOwner.SandboxID).First(&raceRow).Error)
	require.NotNil(t, raceRow.Name)
	require.Equal(t, "race-name", *raceRow.Name)
}
