// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
)

func TestLocalInitAndRollbackStoreAreConcurrencySafe(t *testing.T) {
	l := &local{config: &cubeboxConfig{RootPath: t.TempDir()}}
	require.NoError(t, l.Init(context.Background()))
	t.Cleanup(func() {
		l.dbMu.Lock()
		defer l.dbMu.Unlock()
		if l.db != nil {
			_ = l.db.Close()
		}
	})

	store := l.RollbackStore()
	require.NoError(t, store.Save(rollback.Record{Version: 1, ID: "keep", RequestID: "req"}))

	// Init is what InitHost calls to reopen the CubeStore; persisted intents
	// must survive concurrent reinitialization and other writers.
	var wg sync.WaitGroup
	errs := make(chan error, 72)
	for range 8 {
		wg.Go(func() {
			errs <- l.Init(context.Background())
		})
		for range 8 {
			wg.Go(func() {
				saveErr := store.Save(rollback.Record{Version: 1, ID: "churn", RequestID: "req"})
				_, _, loadErr := store.LoadAll()
				errs <- errors.Join(saveErr, loadErr, store.Remove("churn"))
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	records, quarantined, err := store.LoadAll()
	require.NoError(t, err)
	require.Empty(t, quarantined)
	require.Len(t, records, 1)
	require.Equal(t, "keep", records[0].ID)
}

func TestLocalInitReturnsInitErrorAndLeavesStoreUnavailable(t *testing.T) {
	l := &local{config: &cubeboxConfig{RootPath: t.TempDir()}}
	require.NoError(t, l.Init(context.Background()))
	t.Cleanup(func() {
		l.dbMu.Lock()
		defer l.dbMu.Unlock()
		if l.db != nil {
			_ = l.db.Close()
		}
	})

	badRoot := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(badRoot, nil, 0o600))
	l.config.RootPath = badRoot
	require.Error(t, l.Init(context.Background()))
	_, err := l.Get(context.Background(), "sandbox")
	require.Error(t, err)
	require.Error(t, l.RollbackStore().Save(rollback.Record{Version: 1, ID: "sandbox"}))
}
