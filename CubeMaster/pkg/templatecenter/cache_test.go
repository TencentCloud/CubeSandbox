// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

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

	// Next call after completion must hit the loader again (no persistent cache).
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

func TestGetTemplateRequestAndKindReadsDirectFromDBWithoutCache(t *testing.T) {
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
