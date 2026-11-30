// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package warehouse

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
)

func TestExecuteCleansWorkDirOnFailure(t *testing.T) {
	work := t.TempDir()
	blobs := NewMemBlobStore()
	im := newImporter(nil, blobs, FetchConfig{}, work, time.Minute)
	job := store.ImportJob{
		ID:        "deadbeef",
		Source:    SourceUpload,
		SourceRef: UploadObjectKey("missing"),
		Arch:      "amd64",
	}
	if _, err := im.execute(t.Context(), job, "claim"); err == nil {
		t.Fatal("expected missing-archive error")
	}
	dir := filepath.Join(work, "import-deadbeef")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("work dir leftover after failed import: %v", err)
	}
}

func TestExecuteClearsLeftoverWorkDir(t *testing.T) {
	work := t.TempDir()
	stale := filepath.Join(work, "import-staleid")
	if err := os.MkdirAll(filepath.Join(stale, "junk"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "junk", "leftover"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	blobs := NewMemBlobStore()
	im := newImporter(nil, blobs, FetchConfig{}, work, time.Minute)
	job := store.ImportJob{
		ID:        "staleid",
		Source:    SourceUpload,
		SourceRef: UploadObjectKey("missing"),
		Arch:      "amd64",
	}
	if _, err := im.execute(t.Context(), job, "claim"); err == nil {
		t.Fatal("expected missing-archive error")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("leftover work dir after execute: %v", err)
	}
}

type fakeImportStore struct {
	mu           sync.Mutex
	job          store.ImportJob
	siblings     []store.ImportJob
	claimTokens  map[string]string
	failedToken  string
	requeueToken string
	updates      []string
	uploadChecks int
	inserted     int
	insertKeys   []string
	items        map[string]store.WarehouseItem
	insertFn     func(store.WarehouseItem) (bool, error)
}

func warehouseItemKey(arch, component, version string) string {
	return arch + "|" + component + "|" + version
}

func (f *fakeImportStore) eachJob(fn func(*store.ImportJob)) {
	fn(&f.job)
	for i := range f.siblings {
		fn(&f.siblings[i])
	}
}

func (f *fakeImportStore) ListImportWork(context.Context, time.Duration) ([]store.ImportJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	job := f.job
	return []store.ImportJob{job}, nil
}

func (f *fakeImportStore) ClaimImportJob(_ context.Context, id, token string, staleAfter time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	claimed := false
	f.eachJob(func(job *store.ImportJob) {
		stale := job.Status == store.ImportRunning && time.Since(job.UpdatedAt) > staleAfter
		if job.ID == id && (job.Status == store.ImportPending || stale) {
			job.Status = store.ImportRunning
			job.UpdatedAt = time.Now()
			if f.claimTokens == nil {
				f.claimTokens = make(map[string]string)
			}
			f.claimTokens[id] = token
			claimed = true
		}
	})
	return claimed, nil
}

func (f *fakeImportStore) ownsJob(job *store.ImportJob, id, token string) bool {
	owner, claimed := f.claimTokens[id]
	return job.ID == id && job.Status == store.ImportRunning && claimed && token == owner
}

func (f *fakeImportStore) UpdateImportJob(_ context.Context, id, token, status, _ string, _ int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == f.job.ID && status == store.ImportFailed {
		f.failedToken = token
	}
	applied := false
	f.eachJob(func(job *store.ImportJob) {
		if f.ownsJob(job, id, token) {
			f.updates = append(f.updates, status)
			job.Status = status
			delete(f.claimTokens, id)
			applied = true
		}
	})
	return applied, nil
}

func (f *fakeImportStore) TouchImportJob(_ context.Context, id, token string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ok := false
	f.eachJob(func(job *store.ImportJob) {
		if f.ownsJob(job, id, token) {
			job.UpdatedAt = time.Now()
			ok = true
		}
	})
	return ok, nil
}

func (f *fakeImportStore) RequeueImportJob(_ context.Context, id, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == f.job.ID {
		f.requeueToken = token
	}
	f.eachJob(func(job *store.ImportJob) {
		if f.ownsJob(job, id, token) {
			job.Status = store.ImportPending
			delete(f.claimTokens, id)
		}
	})
	return nil
}

func (f *fakeImportStore) GetImportJob(_ context.Context, id string) (*store.ImportJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found *store.ImportJob
	f.eachJob(func(job *store.ImportJob) {
		if job.ID == id {
			cp := *job
			found = &cp
		}
	})
	return found, nil
}

func (f *fakeImportStore) InsertClaimedWarehouseItem(_ context.Context, id, token string, item store.WarehouseItem) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	owned := false
	f.eachJob(func(job *store.ImportJob) {
		owned = owned || f.ownsJob(job, id, token)
	})
	if !owned {
		return false, store.ErrImportClaimLost
	}
	if f.insertFn != nil {
		return f.insertFn(item)
	}
	if f.items == nil {
		f.items = map[string]store.WarehouseItem{}
	}
	key := warehouseItemKey(item.Arch, item.Component, item.Version)
	if _, ok := f.items[key]; ok {
		return false, nil
	}
	f.items[key] = item
	f.insertKeys = append(f.insertKeys, key)
	f.inserted++
	return true, nil
}

func (f *fakeImportStore) GetWarehouseItem(_ context.Context, arch, component, version string) (*store.WarehouseItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item, ok := f.items[warehouseItemKey(arch, component, version)]
	if !ok {
		return nil, nil
	}
	cp := item
	return &cp, nil
}

func (f *fakeImportStore) ListWarehouseItems(context.Context) ([]store.WarehouseItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.WarehouseItem
	for _, item := range f.items {
		out = append(out, item)
	}
	return out, nil
}

func (f *fakeImportStore) CountLiveImportJobsBySourceRef(_ context.Context, sourceRef string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadChecks++
	n := 0
	f.eachJob(func(job *store.ImportJob) {
		if job.ID == "" {
			return
		}
		if job.SourceRef == sourceRef && isLiveImportStatus(job.Status) {
			n++
		}
	})
	return n, nil
}

func putUpload(t *testing.T, blobs BlobStore, src string) string {
	t.Helper()
	key := UploadObjectKey("11111111-1111-1111-1111-111111111111")
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := blobs.Put(context.Background(), key, f, "application/gzip"); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestDrainClaimsOnce(t *testing.T) {
	root := t.TempDir()
	archive := buildFakeOneClick(t, filepath.Join(root, "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	fake := &fakeImportStore{job: store.ImportJob{
		ID:        "job-1",
		Source:    SourceUpload,
		SourceRef: key,
		Tag:       "v0.6.0",
		Arch:      "amd64",
		Status:    store.ImportPending,
	}}
	work := t.TempDir()
	imA := newImporter(fake, blobs, FetchConfig{}, work, time.Minute)
	imB := newImporter(fake, blobs, FetchConfig{}, work, time.Minute)

	var start, done sync.WaitGroup
	start.Add(2)
	done.Add(2)
	run := func(im *Importer) {
		defer done.Done()
		start.Done()
		start.Wait()
		im.drain(context.Background())
	}
	go run(imA)
	go run(imB)
	done.Wait()

	got := imA.executeCount.Load() + imB.executeCount.Load()
	if got != 1 {
		t.Fatalf("execute count=%d want 1", got)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if _, ok := fake.claimTokens[fake.job.ID]; ok {
		t.Fatal("completed job retained a claim token")
	}
	if len(fake.updates) != 1 || fake.updates[0] != store.ImportSucceeded {
		t.Fatalf("updates=%v want one succeeded", fake.updates)
	}
	if fake.inserted == 0 {
		t.Fatal("winner did not insert warehouse items")
	}
}

// Hold the download open while the two replicas renew or lose their claims.
type pausedImportDownload struct {
	BlobStore
	resume <-chan struct{}
}

func (b pausedImportDownload) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.resume:
		return b.BlobStore.Get(ctx, key)
	}
}

func TestDrainAfterLeaseTakeover(t *testing.T) {
	archive := buildFakeOneClick(t, filepath.Join(t.TempDir(), "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fake := &fakeImportStore{job: store.ImportJob{
			ID: "takeover", Source: SourceUpload, SourceRef: key,
			Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
		}}
		first := newImporter(fake, pausedImportDownload{BlobStore: blobs}, FetchConfig{}, t.TempDir(), time.Minute)
		resume := make(chan struct{})
		next := newImporter(fake, pausedImportDownload{BlobStore: blobs, resume: resume}, FetchConfig{}, t.TempDir(), time.Minute)

		go first.drain(ctx)
		synctest.Wait()
		firstToken := fake.claimTokens[fake.job.ID]
		time.Sleep(importHeartbeatInterval)
		synctest.Wait()
		if firstToken == "" || !fake.job.UpdatedAt.Equal(time.Now()) || fake.job.Status != store.ImportRunning {
			t.Fatalf("first worker did not renew its claim: %+v", fake.job)
		}

		// Model the first replica pausing long enough for another replica to claim its job.
		fake.job.UpdatedAt = time.Now().Add(-DefaultImportClaimStaleAfter - time.Second)
		go next.drain(ctx)
		synctest.Wait()
		if current := fake.claimTokens[fake.job.ID]; current == "" || current == firstToken {
			t.Fatal("takeover did not assign a fresh token")
		}
		time.Sleep(importHeartbeatInterval)
		synctest.Wait()
		if fake.failedToken != firstToken || len(fake.updates) != 0 || fake.job.Status != store.ImportRunning {
			t.Fatalf("lost claim failure: token=%q applied updates=%v status=%q", fake.failedToken, fake.updates, fake.job.Status)
		}
		if fake.uploadChecks != 0 {
			t.Fatal("old worker attempted upload cleanup")
		}
		if _, err := blobs.Stat(ctx, key); err != nil {
			t.Fatalf("upload unavailable to current worker: %v", err)
		}

		close(resume)
		synctest.Wait()
		if len(fake.updates) != 1 || fake.job.Status != store.ImportSucceeded {
			t.Fatalf("current worker completion: applied updates=%v status=%q", fake.updates, fake.job.Status)
		}
	})
}

type pausedImportPut struct {
	BlobStore
	started chan struct{}
}

func (b pausedImportPut) Put(ctx context.Context, _ string, _ io.Reader, _ string) (ObjectInfo, error) {
	close(b.started)
	<-ctx.Done()
	return ObjectInfo{}, ctx.Err()
}

func TestDrainCancelsInstallAfterLeaseTakeover(t *testing.T) {
	archive := buildFakeOneClick(t, filepath.Join(t.TempDir(), "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fake := &fakeImportStore{job: store.ImportJob{
			ID: "install-takeover", Source: SourceUpload, SourceRef: key,
			Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
		}}
		started := make(chan struct{})
		im := newImporter(fake, pausedImportPut{BlobStore: blobs, started: started}, FetchConfig{}, t.TempDir(), time.Minute)
		go im.drain(ctx)
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("importer did not start installing")
		}

		fake.job.UpdatedAt = time.Now().Add(-DefaultImportClaimStaleAfter - time.Second)
		if ok, err := fake.ClaimImportJob(ctx, fake.job.ID, "new", im.staleAfter()); err != nil || !ok {
			t.Fatalf("takeover: ok=%v err=%v", ok, err)
		}
		time.Sleep(importHeartbeatInterval)
		synctest.Wait()
		if fake.failedToken == "" || len(fake.updates) != 0 || fake.inserted != 0 {
			t.Fatalf("canceled install: completion token=%q updates=%v inserted=%d", fake.failedToken, fake.updates, fake.inserted)
		}
	})
}

func executeClaimed(t *testing.T, im *Importer, fake *fakeImportStore, job store.ImportJob) error {
	t.Helper()
	fake.job = job
	if claimed, err := fake.ClaimImportJob(t.Context(), job.ID, "claim", time.Minute); err != nil || !claimed {
		t.Fatalf("claim test job: claimed=%v err=%v", claimed, err)
	}
	_, err := im.execute(t.Context(), job, "claim")
	return err
}

func TestExecuteInsertsWhenObjectMissingRow(t *testing.T) {
	root := t.TempDir()
	archive := buildFakeOneClick(t, filepath.Join(root, "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	fake := &fakeImportStore{}
	im := newImporter(fake, blobs, FetchConfig{}, t.TempDir(), time.Minute)
	job := store.ImportJob{
		ID: "repair-1", Source: SourceUpload, SourceRef: key,
		Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
	}
	if err := executeClaimed(t, im, fake, job); err != nil {
		t.Fatalf("execute: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if _, ok := fake.items[warehouseItemKey(ArchAMD64, ComponentShim, "v0.6.0")]; !ok {
		t.Fatal("missing warehouse row for imported shim")
	}
}

func TestExecuteSkipsWhenRowExists(t *testing.T) {
	root := t.TempDir()
	archive := buildFakeOneClick(t, filepath.Join(root, "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	shimKey := warehouseItemKey(ArchAMD64, ComponentShim, "v0.6.0")
	fake := &fakeImportStore{items: map[string]store.WarehouseItem{
		shimKey: {Arch: ArchAMD64, Component: ComponentShim, Version: "v0.6.0"},
	}}
	im := newImporter(fake, blobs, FetchConfig{}, t.TempDir(), time.Minute)
	job := store.ImportJob{
		ID: "skip-1", Source: SourceUpload, SourceRef: key,
		Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
	}
	if err := executeClaimed(t, im, fake, job); err != nil {
		t.Fatalf("execute: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, k := range fake.insertKeys {
		if k == shimKey {
			t.Fatal("inserted existing shim key")
		}
	}
}

func TestInsertFalseDoesNotDeleteCanonicalObject(t *testing.T) {
	root := t.TempDir()
	archive := buildFakeOneClick(t, filepath.Join(root, "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	fake := &fakeImportStore{insertFn: func(store.WarehouseItem) (bool, error) {
		return false, nil
	}}
	im := newImporter(fake, blobs, FetchConfig{}, t.TempDir(), time.Minute)
	job := store.ImportJob{
		ID: "race-1", Source: SourceUpload, SourceRef: key,
		Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
	}
	if err := executeClaimed(t, im, fake, job); err != nil {
		t.Fatalf("execute: %v", err)
	}
	objKey := ObjectKey(ArchAMD64, ComponentShim, "v0.6.0")
	if _, err := blobs.Stat(context.Background(), objKey); err != nil {
		t.Fatalf("canonical object deleted after inserted=false: %v", err)
	}
}

func TestRunJobDeletesUploadWhenNoLiveSiblings(t *testing.T) {
	root := t.TempDir()
	src := buildFakeOneClick(t, filepath.Join(root, "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, src)
	fake := &fakeImportStore{job: store.ImportJob{
		ID: "job-a", Source: SourceUpload, SourceRef: key,
		Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
	}}
	im := newImporter(fake, blobs, FetchConfig{}, t.TempDir(), time.Minute)
	im.drain(t.Context())
	if _, err := blobs.Stat(context.Background(), key); !IsNotExist(err) {
		t.Fatalf("upload left after last job: %v", err)
	}
}

type pausedUploadCleanupStore struct {
	*fakeImportStore
	started, resume chan struct{}
	touches         int
}

func (s *pausedUploadCleanupStore) CountLiveImportJobsBySourceRef(ctx context.Context, key string) (int, error) {
	close(s.started)
	<-s.resume
	return s.fakeImportStore.CountLiveImportJobsBySourceRef(ctx, key)
}

func (s *pausedUploadCleanupStore) TouchImportJob(ctx context.Context, id, token string) (bool, error) {
	s.touches++
	return s.fakeImportStore.TouchImportJob(ctx, id, token)
}

func TestRunJobStopsHeartbeatBeforeUploadCleanup(t *testing.T) {
	archive := buildFakeOneClick(t, filepath.Join(t.TempDir(), "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, archive)
	synctest.Test(t, func(t *testing.T) {
		s := &pausedUploadCleanupStore{
			fakeImportStore: &fakeImportStore{job: store.ImportJob{
				ID: "heartbeat-cleanup", Source: SourceUpload, SourceRef: key,
				Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
			}},
			started: make(chan struct{}),
			resume:  make(chan struct{}),
		}
		defer close(s.resume)
		im := newImporter(s, blobs, FetchConfig{}, t.TempDir(), time.Minute)
		go im.runJob(t.Context(), s.job)
		synctest.Wait()
		select {
		case <-s.started:
		default:
			t.Fatal("upload cleanup did not start")
		}
		if s.job.Status != store.ImportSucceeded {
			t.Fatalf("status during cleanup=%q, want succeeded", s.job.Status)
		}
		time.Sleep(importHeartbeatInterval)
		synctest.Wait()
		if s.touches != 0 {
			t.Fatalf("heartbeat attempted %d renewals during upload cleanup", s.touches)
		}
	})
}

func TestRunJobKeepsUploadWhileSiblingLive(t *testing.T) {
	root := t.TempDir()
	src := buildFakeOneClick(t, filepath.Join(root, "pkg"), "v0.6.0")
	blobs := NewMemBlobStore()
	key := putUpload(t, blobs, src)
	jobA := store.ImportJob{
		ID: "job-a", Source: SourceUpload, SourceRef: key,
		Tag: "v0.6.0", Arch: ArchAMD64, Status: store.ImportPending,
	}
	jobB := store.ImportJob{
		ID: "job-b", Source: SourceUpload, SourceRef: key,
		Tag: "v0.6.0", Arch: ArchARM64, Status: store.ImportPending,
	}
	fake := &fakeImportStore{job: jobA, siblings: []store.ImportJob{jobB}}
	im := newImporter(fake, blobs, FetchConfig{}, t.TempDir(), time.Minute)
	im.drain(t.Context())
	if _, err := blobs.Stat(context.Background(), key); err != nil {
		t.Fatalf("upload removed while sibling pending: %v", err)
	}
	im.runJob(t.Context(), jobB)
	if fake.siblings[0].Status != store.ImportSucceeded {
		t.Fatalf("second import finished with status %q", fake.siblings[0].Status)
	}
	if _, err := blobs.Stat(context.Background(), key); !IsNotExist(err) {
		t.Fatalf("upload left after last sibling: %v", err)
	}
}

func TestSweepUploadsTTL(t *testing.T) {
	blobs := NewMemBlobStore()
	ctx := context.Background()
	oldKey, newKey, liveKey := uploadsPrefix+"old.tar.gz", uploadsPrefix+"new.tar.gz", uploadsPrefix+"live.tar.gz"
	for _, key := range []string{oldKey, newKey, liveKey} {
		if _, err := blobs.Put(ctx, key, strings.NewReader("pkg"), "application/gzip"); err != nil {
			t.Fatal(err)
		}
	}
	blobs.SetLastModified(oldKey, time.Now().Add(-3*time.Hour))
	blobs.SetLastModified(liveKey, time.Now().Add(-3*time.Hour))
	fake := &fakeImportStore{job: store.ImportJob{
		ID: "live-1", Source: SourceUpload, SourceRef: liveKey,
		Status: store.ImportPending,
	}}
	im := newImporter(fake, blobs, FetchConfig{}, t.TempDir(), time.Minute)
	im.uploadTTL = time.Hour
	im.sweepUploads(ctx)
	if _, err := blobs.Stat(ctx, oldKey); !IsNotExist(err) {
		t.Fatal("stale unreferenced upload was not swept")
	}
	if _, err := blobs.Stat(ctx, newKey); err != nil {
		t.Fatalf("fresh upload swept: %v", err)
	}
	if _, err := blobs.Stat(ctx, liveKey); err != nil {
		t.Fatalf("live-job upload swept: %v", err)
	}
}

func TestReleaseHeldRequeues(t *testing.T) {
	for _, tt := range []struct {
		name, heldToken, wantStatus string
	}{
		{"current claim", "current", store.ImportPending},
		{"stale claim", "stale", store.ImportRunning},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeImportStore{claimTokens: map[string]string{"held-1": "current"}, job: store.ImportJob{ID: "held-1", Status: store.ImportRunning}}
			im := newImporter(fake, NewMemBlobStore(), FetchConfig{}, t.TempDir(), time.Minute)
			runCtx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			im.held["held-1"] = heldImport{token: tt.heldToken, cancel: cancel}
			im.ReleaseHeld(t.Context())
			if !errors.Is(context.Cause(runCtx), errImportReleased) {
				t.Fatal("held import was not canceled")
			}
			if fake.job.Status != tt.wantStatus || fake.requeueToken != tt.heldToken {
				t.Fatalf("status=%q want %q; requeue token=%q", fake.job.Status, tt.wantStatus, fake.requeueToken)
			}
		})
	}
}

func TestShutdownRequeuesAfterWorkerHasExited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stopImporter := context.WithCancel(t.Context())
		defer stopImporter()
		fake := &fakeImportStore{job: store.ImportJob{
			ID: "shutdown", Source: SourceUpload, SourceRef: "uploads/package.tar.gz", Status: store.ImportPending,
		}}
		im := newImporter(fake, pausedImportDownload{BlobStore: NewMemBlobStore()}, FetchConfig{}, t.TempDir(), time.Minute)
		done := make(chan struct{})
		go func() {
			defer close(done)
			im.drain(ctx)
		}()
		synctest.Wait()
		token := fake.claimTokens[fake.job.ID]
		if token == "" {
			t.Fatal("worker did not claim the import")
		}
		stopImporter()
		<-done
		im.ReleaseHeld(t.Context())
		if fake.job.Status != store.ImportPending || fake.requeueToken != token || len(fake.updates) != 0 {
			t.Fatalf("shutdown: status=%q requeue token=%q applied updates=%v", fake.job.Status, fake.requeueToken, fake.updates)
		}
	})
}

type cancelAfterClaimStore struct {
	*fakeImportStore
	stopImporter context.CancelFunc
}

func (s cancelAfterClaimStore) ClaimImportJob(ctx context.Context, id, token string, staleAfter time.Duration) (bool, error) {
	if ok, err := s.fakeImportStore.ClaimImportJob(ctx, id, token, staleAfter); !ok || err != nil {
		return ok, err
	}
	s.stopImporter()
	return false, ctx.Err()
}

func TestShutdownRequeuesWhenClaimResponseIsLost(t *testing.T) {
	ctx, stopImporter := context.WithCancel(t.Context())
	defer stopImporter()
	fake := &fakeImportStore{job: store.ImportJob{ID: "claim-response-lost", Status: store.ImportPending}}
	im := newImporter(cancelAfterClaimStore{fake, stopImporter}, NewMemBlobStore(), FetchConfig{}, t.TempDir(), time.Minute)
	im.drain(ctx)
	token := fake.claimTokens[fake.job.ID]
	if token == "" {
		t.Fatal("test claim did not reach the store")
	}
	im.ReleaseHeld(t.Context())
	if fake.job.Status != store.ImportPending || fake.requeueToken != token {
		t.Fatalf("shutdown: status=%q requeue token=%q", fake.job.Status, fake.requeueToken)
	}
}

func TestImporterGCThrottled(t *testing.T) {
	inner := NewMemBlobStore()
	gc := &gcCountStore{BlobStore: inner}
	im := newImporter(&fakeImportStore{}, gc, FetchConfig{}, t.TempDir(), time.Minute)
	ctx := context.Background()
	im.maybeGC(ctx)
	if gc.n != 0 {
		t.Fatalf("GC within interval = %d want 0", gc.n)
	}
	im.lastGC = time.Now().Add(-2 * time.Hour)
	im.maybeGC(ctx)
	if gc.n != 1 {
		t.Fatalf("GC after interval = %d want 1", gc.n)
	}
	im.maybeGC(ctx)
	if gc.n != 1 {
		t.Fatalf("GC on next call = %d want 1", gc.n)
	}
}

type gcCountStore struct {
	BlobStore
	n int
}

func (g *gcCountStore) GC(context.Context) error {
	g.n++
	return nil
}

func TestMemBlobStorePutPartSize(t *testing.T) {
	m := NewMemBlobStore()
	if m.PutPartSize() != PutPartSize {
		t.Fatalf("part size=%d want %d", m.PutPartSize(), PutPartSize)
	}
	if PutPartSize != 64<<20 {
		t.Fatalf("PutPartSize=%d want 64MiB", PutPartSize)
	}
}

func TestPutCanceledReaderDoesNotLeaveObject(t *testing.T) {
	blobs := NewMemBlobStore()
	_, err := blobs.Put(context.Background(), "uploads/fail.tar.gz", failReader{}, "application/gzip")
	if err == nil {
		t.Fatal("expected put error")
	}
	if _, statErr := blobs.Stat(context.Background(), "uploads/fail.tar.gz"); !IsNotExist(statErr) {
		t.Fatal("failed put left an object")
	}
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, os.ErrClosed }
