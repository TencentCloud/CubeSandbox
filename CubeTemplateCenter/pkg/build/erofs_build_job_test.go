// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// capturingReporter records every status report it receives and answers
// each one with a status code taken from statusFor (defaulting to 200).
type capturingReporter struct {
	mu      sync.Mutex
	reports []map[string]any
	srv     *httptest.Server
}

func newCapturingReporter(t *testing.T, statusFor func(call int, fields map[string]any) int) (*Reporter, *capturingReporter) {
	t.Helper()
	cr := &capturingReporter{}
	cr.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]any
		_ = json.NewDecoder(r.Body).Decode(&fields)
		cr.mu.Lock()
		cr.reports = append(cr.reports, fields)
		n := len(cr.reports)
		cr.mu.Unlock()
		status := http.StatusOK
		if statusFor != nil {
			status = statusFor(n, fields)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(cr.srv.Close)
	r := NewReporter()
	r.masterURL = cr.srv.URL
	t.Cleanup(r.Close)
	return r, cr
}

func (cr *capturingReporter) byStatus(status string) map[string]any {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	for i := len(cr.reports) - 1; i >= 0; i-- {
		if s, _ := cr.reports[i]["status"].(string); s == status {
			return cr.reports[i]
		}
	}
	return nil
}

func (cr *capturingReporter) count() int {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	return len(cr.reports)
}

func (cr *capturingReporter) snapshot() []map[string]any {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	return append([]map[string]any(nil), cr.reports...)
}

// newTestErofsBuildJob builds an erofsBuildJob wired to fakes, with a real
// mkfs.erofs converter (skips the test if unavailable).
func newTestErofsBuildJob(t *testing.T, reporter *Reporter, blobs erofsBlobRecords, store memObjectStore, openImage func(ctx context.Context, source *image.PreparedSource, workDir string) ([]erofs.Layer, func(), error)) *erofsBuildJob {
	t.Helper()
	return &erofsBuildJob{
		JobID:       "job-erofs-1",
		ArtifactID:  "rfs-erofs-1",
		Fingerprint: "fp-erofs-1",
		Request:     &types.CreateTemplateFromImageReq{},
		Source:      &image.PreparedSource{Digest: "sha256:" + hexFill('f'), ConfigJSON: "{}", MasterNodeIP: "http://master.example"},
		Converter:   realEROFSConverter(t),
		Store:       store,
		Backend:     "fs",
		Blobs:       blobs,
		WorkDir:     t.TempDir(),
		Reporter:    reporter,
		Logger:      cubelog.WithContext(context.Background()),
		openImage:   openImage,
	}
}

func oneLayerTarOpen(layers []erofs.Layer) func(ctx context.Context, source *image.PreparedSource, workDir string) ([]erofs.Layer, func(), error) {
	return func(context.Context, *image.PreparedSource, string) ([]erofs.Layer, func(), error) {
		return layers, func() {}, nil
	}
}

func singleFakeLayer(t *testing.T) *fakeLayer {
	t.Helper()
	return newFakeLayer(buildFakeLayerTar(t, "erofs build job test marker"))
}

func TestErofsBuildJobRunSuccessReportsBuiltManifest(t *testing.T) {
	reporter, cr := newCapturingReporter(t, nil)
	blobs := newFakeLeaseIndex()
	store := newMemObjectStore()
	layer := singleFakeLayer(t)

	job := newTestErofsBuildJob(t, reporter, blobs, store, oneLayerTarOpen([]erofs.Layer{layer}))
	if err := job.run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}

	built := cr.byStatus("BUILT")
	if built == nil {
		t.Fatal("no BUILT report captured")
	}
	if got := built["rootfs_format"]; got != templatecenter.RootfsFormatEROFS {
		t.Fatalf("rootfs_format = %v, want %q", got, templatecenter.RootfsFormatEROFS)
	}
	if _, ok := built["ext4_path"]; ok {
		t.Fatalf("BUILT payload must not carry ext4_path, got %+v", built)
	}
	if _, ok := built["ext4_sha256"]; ok {
		t.Fatalf("BUILT payload must not carry ext4_sha256, got %+v", built)
	}
	manifestJSON, _ := built["rootfs_manifest"].(string)
	if manifestJSON == "" {
		t.Fatal("rootfs_manifest missing from BUILT payload")
	}
	m, err := rootfsmanifest.Parse([]byte(manifestJSON))
	if err != nil {
		t.Fatalf("parse rootfs_manifest: %v", err)
	}
	metaObj, err := store.Get(context.Background(), m.Meta.ObjectKey)
	if err != nil {
		t.Fatalf("get stored meta object: %v", err)
	}
	var buf bytes.Buffer
	if _, err := erofs.Decompress(&buf, metaObj); err != nil {
		metaObj.Close()
		t.Fatalf("decompress meta: %v", err)
	}
	metaObj.Close()
	if err := m.VerifyMeta(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("VerifyMeta: %v", err)
	}
	reused, ok := built["reused_diff_ids"].([]any)
	if !ok {
		t.Fatalf("reused_diff_ids missing or wrong type: %#v", built["reused_diff_ids"])
	}
	if len(reused) != 0 {
		t.Fatalf("reused_diff_ids = %v, want empty (nothing was reused)", reused)
	}
	if backend, _ := built["storage_backend"].(string); backend != "fs" {
		t.Fatalf("storage_backend = %q, want fs", backend)
	}
	if len(blobs.abandonCalls) != 0 {
		t.Fatalf("Abandon called on a successful build: %+v", blobs.abandonCalls)
	}
	if cr.count() != 1 {
		t.Fatalf("expected exactly 1 report (BUILT), got %d: %+v", cr.count(), cr.snapshot())
	}
}

func TestErofsBuildJobRunBuiltReport409AbandonsFreshlyStoredObjects(t *testing.T) {
	reporter, cr := newCapturingReporter(t, func(call int, fields map[string]any) int {
		if s, _ := fields["status"].(string); s == "BUILT" {
			return http.StatusConflict
		}
		return http.StatusOK
	})
	blobs := newFakeLeaseIndex()
	store := newMemObjectStore()
	layer := singleFakeLayer(t)

	job := newTestErofsBuildJob(t, reporter, blobs, store, oneLayerTarOpen([]erofs.Layer{layer}))
	err := job.run(context.Background())
	if err == nil {
		t.Fatal("run() = nil, want an error after CubeMaster rejected the BUILT report with 409")
	}
	if cr.byStatus("BUILT") == nil {
		t.Fatal("no BUILT report was attempted")
	}
	stored := blobs.totalAbandoned()
	if len(stored) == 0 {
		t.Fatal("Abandon was not called after a 409 BUILT rejection")
	}
	// Every stored object is freshly produced by this run (one layer, inject,
	// meta); none can be a "reused" layer since nothing was reused.
	roles := map[rootfsmanifest.Role]int{}
	for _, o := range stored {
		roles[o.Role]++
		if o.Blob.ObjectKey == "" || o.Blob.CompressedSize <= 0 {
			t.Fatalf("abandoned object missing identity: %+v", o)
		}
	}
	if roles[rootfsmanifest.RoleLayer] != 1 || roles[rootfsmanifest.RoleInject] != 1 || roles[rootfsmanifest.RoleMeta] != 1 {
		t.Fatalf("abandoned roles = %+v, want exactly 1 layer, 1 inject, 1 meta", roles)
	}
}

// TestErofsBuildJobRunBuiltReportExhaustsRetriesNoAbandon checks the
// persistent-5xx case: CubeMaster never gives a terminal answer (the report
// is retried, not rejected), so run() must fail WITHOUT abandoning the
// objects it stored — there is no reason to believe CubeMaster will not
// eventually register them, and abandoning them here would race a BUILT
// report that might still land after this process gives up retrying.
func TestErofsBuildJobRunBuiltReportExhaustsRetriesNoAbandon(t *testing.T) {
	withShrunkBackoff(t)
	reporter, cr := newCapturingReporter(t, func(call int, fields map[string]any) int {
		return http.StatusServiceUnavailable
	})
	blobs := newFakeLeaseIndex()
	store := newMemObjectStore()
	layer := singleFakeLayer(t)

	job := newTestErofsBuildJob(t, reporter, blobs, store, oneLayerTarOpen([]erofs.Layer{layer}))
	err := job.run(context.Background())
	if err == nil {
		t.Fatal("run() = nil, want an error once the BUILT report's retry budget is exhausted")
	}
	if len(blobs.abandonCalls) != 0 {
		t.Fatalf("Abandon must not be called when the BUILT report was retried (not terminally rejected), got %+v", blobs.abandonCalls)
	}
	if cr.byStatus("BUILT") == nil {
		t.Fatalf("no BUILT report was attempted; reports=%+v", cr.snapshot())
	}
}

func TestErofsBuildJobRunImageOpenFailureReportsFailedWithoutAbandon(t *testing.T) {
	reporter, cr := newCapturingReporter(t, nil)
	blobs := newFakeLeaseIndex()
	store := newMemObjectStore()

	openErr := errors.New("open image layers: boom")
	job := newTestErofsBuildJob(t, reporter, blobs, store, func(context.Context, *image.PreparedSource, string) ([]erofs.Layer, func(), error) {
		return nil, nil, openErr
	})
	err := job.run(context.Background())
	if err == nil {
		t.Fatal("run() = nil, want an error")
	}
	failed := cr.byStatus("FAILED")
	if failed == nil {
		t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
	}
	if len(blobs.abandonCalls) != 0 {
		t.Fatalf("Abandon must not be called when nothing was ever stored, got %+v", blobs.abandonCalls)
	}
}

// TestErofsBuildJobRunLayerConvertFailureReportsFailed checks that a build
// that fails while converting its only layer reports FAILED. Since the
// failure happens before any object is stored (the single layer never
// reaches erofs's store step), erofs.BuildError.Stored is empty and
// j.abandon is consequently a no-op (see its "len(stored) == 0" guard) —
// this is the ACTUAL behavior, not the "whatever was stored before the
// failure" framing in the general case, which only has teeth when at least
// one object was already stored before the failing one (see
// TestErofsBuildJobAbandonForwardsStoredObjects for that forwarding logic
// tested directly).
func TestErofsBuildJobRunLayerConvertFailureReportsFailed(t *testing.T) {
	reporter, cr := newCapturingReporter(t, nil)
	blobs := newFakeLeaseIndex()
	store := newMemObjectStore()
	layer := singleFakeLayer(t)
	layer.openErr = errors.New("layer open: simulated failure")

	job := newTestErofsBuildJob(t, reporter, blobs, store, oneLayerTarOpen([]erofs.Layer{layer}))
	err := job.run(context.Background())
	if err == nil {
		t.Fatal("run() = nil, want an error")
	}
	if cr.byStatus("FAILED") == nil {
		t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
	}
	if len(blobs.abandonCalls) != 0 {
		t.Fatalf("Abandon called though nothing was stored before the single layer failed: %+v", blobs.abandonCalls)
	}
}

// TestErofsBuildJobAbandonForwardsStoredObjects unit-tests j.abandon
// directly: it must forward exactly the given StoredObject list to
// j.Blobs.Abandon with this job's artifact and converter id.
func TestErofsBuildJobAbandonForwardsStoredObjects(t *testing.T) {
	blobs := newFakeLeaseIndex()
	job := &erofsBuildJob{
		// abandon only ever calls Converter.ID(), which does not run the
		// binary, so this test needs no real converter (see item 2 of the
		// fixup ticket: CI must not skip tests that do not need mkfs.erofs).
		ArtifactID: "rfs-abandon-1",
		Converter:  &erofs.Converter{},
		Blobs:      blobs,
		Logger:     cubelog.WithContext(context.Background()),
	}
	stored := []erofs.StoredObject{
		{Role: rootfsmanifest.RoleLayer, Blob: rootfsmanifest.Blob{SHA256: "sha256:" + hexFill('a'), Size: 4096, CompressedSize: 64, ObjectKey: "erofs/layers/x/a.erofs.zst"}},
		{Role: rootfsmanifest.RoleMeta, Blob: rootfsmanifest.Blob{SHA256: "sha256:" + hexFill('b'), Size: 4096, CompressedSize: 64, ObjectKey: "erofs/artifacts/rfs-abandon-1/meta-b.erofs.zst"}},
	}
	job.abandon(context.Background(), stored)
	if len(blobs.abandonCalls) != 1 {
		t.Fatalf("abandonCalls = %d, want 1", len(blobs.abandonCalls))
	}
	if got := blobs.abandonCalls[0]; len(got) != 2 || got[0] != stored[0] || got[1] != stored[1] {
		t.Fatalf("abandon forwarded %+v, want %+v", got, stored)
	}
}

// TestErofsBuildJobAbandonSkipsWhenNothingStored checks the no-op guard.
func TestErofsBuildJobAbandonSkipsWhenNothingStored(t *testing.T) {
	blobs := newFakeLeaseIndex()
	job := &erofsBuildJob{ArtifactID: "a", Converter: &erofs.Converter{}, Blobs: blobs, Logger: cubelog.WithContext(context.Background())}
	job.abandon(context.Background(), nil)
	if len(blobs.abandonCalls) != 0 {
		t.Fatalf("abandon called Blobs.Abandon with nothing stored: %+v", blobs.abandonCalls)
	}
}

// TestErofsBuildJobRenewReusedLeasesFailsWhenNoLongerAvailable unit-tests
// renewReusedLeases directly: a diff id whose renewed lease comes back
// anything other than LeaseAvailable fails with ErrLayerBlobDeleting.
func TestErofsBuildJobRenewReusedLeasesFailsWhenNoLongerAvailable(t *testing.T) {
	diffID := "sha256:" + hexFill('a')
	blobs := newFakeLeaseIndex()
	blobs.leases[diffID] = erofs.LayerLease{DiffID: diffID, Status: erofs.LeaseDeleting}

	job := &erofsBuildJob{Converter: &erofs.Converter{}, Blobs: blobs}
	err := job.renewReusedLeases(context.Background(), []string{diffID})
	if !errors.Is(err, erofs.ErrLayerBlobDeleting) {
		t.Fatalf("renewReusedLeases error = %v, want ErrLayerBlobDeleting", err)
	}
}

func TestErofsBuildJobRenewReusedLeasesSucceedsWhenAvailable(t *testing.T) {
	diffID := "sha256:" + hexFill('a')
	blobs := newFakeLeaseIndex()
	blobs.leases[diffID] = erofs.LayerLease{DiffID: diffID, Status: erofs.LeaseAvailable, Blob: rootfsmanifest.Blob{
		DiffID: diffID, SHA256: "sha256:" + hexFill('b'), Size: 4096, CompressedSize: 64, ObjectKey: "erofs/layers/x/y.erofs.zst",
	}}
	job := &erofsBuildJob{Converter: &erofs.Converter{}, Blobs: blobs}
	if err := job.renewReusedLeases(context.Background(), []string{diffID}); err != nil {
		t.Fatalf("renewReusedLeases: %v", err)
	}
}

// fixedCountLeaseIndex always answers Lease with a fixed-length slice of
// LeaseAvailable results, regardless of how many diff ids were asked for,
// to exercise renewReusedLeases's defense against a result count that does
// not match the request.
type fixedCountLeaseIndex struct{ n int }

func (f fixedCountLeaseIndex) Lease(_ context.Context, _ string, diffIDs []string) ([]erofs.LayerLease, error) {
	out := make([]erofs.LayerLease, f.n)
	for i := range out {
		out[i] = erofs.LayerLease{DiffID: "sha256:" + hexFill('a'), Status: erofs.LeaseAvailable}
	}
	return out, nil
}

func (fixedCountLeaseIndex) Abandon(context.Context, string, string, []erofs.StoredObject) (int, error) {
	return 0, nil
}

func TestErofsBuildJobRenewReusedLeasesRejectsWrongResultCount(t *testing.T) {
	job := &erofsBuildJob{Converter: &erofs.Converter{}, Blobs: fixedCountLeaseIndex{n: 1}}
	diffIDs := []string{"sha256:" + hexFill('a'), "sha256:" + hexFill('b')}
	err := job.renewReusedLeases(context.Background(), diffIDs)
	if err == nil {
		t.Fatal("renewReusedLeases = nil, want an error (2 diff ids leased, 1 result returned)")
	}
}

// outOfOrderLeaseIndex answers with the requested diff ids' results
// deliberately swapped, to check that renewReusedLeases matches each result
// to its request by position, not merely by count.
type outOfOrderLeaseIndex struct{}

func (outOfOrderLeaseIndex) Lease(_ context.Context, _ string, diffIDs []string) ([]erofs.LayerLease, error) {
	out := make([]erofs.LayerLease, len(diffIDs))
	for i, d := range diffIDs {
		// Shift every result one position to the right, wrapping around, so
		// result[i] never actually answers diffIDs[i] when there is more
		// than one id.
		out[(i+1)%len(diffIDs)] = erofs.LayerLease{DiffID: d, Status: erofs.LeaseAvailable}
	}
	return out, nil
}

func (outOfOrderLeaseIndex) Abandon(context.Context, string, string, []erofs.StoredObject) (int, error) {
	return 0, nil
}

func TestErofsBuildJobRenewReusedLeasesRejectsOutOfOrderResult(t *testing.T) {
	job := &erofsBuildJob{Converter: &erofs.Converter{}, Blobs: outOfOrderLeaseIndex{}}
	diffIDs := []string{"sha256:" + hexFill('a'), "sha256:" + hexFill('b')}
	err := job.renewReusedLeases(context.Background(), diffIDs)
	if err == nil {
		t.Fatal("renewReusedLeases = nil, want an error (results answer a different diff id than requested at that position)")
	}
}

// revokingLeaseIndex answers "available" (with a fixed lease) on its first
// Lease call and "missing" on every subsequent call, modeling a layer blob
// whose lease expired between the build and the pre-BUILT renewal.
type revokingLeaseIndex struct {
	available erofs.LayerLease

	mu           sync.Mutex
	calls        int
	abandonCalls [][]erofs.StoredObject
}

func (r *revokingLeaseIndex) Lease(_ context.Context, _ string, diffIDs []string) ([]erofs.LayerLease, error) {
	r.mu.Lock()
	r.calls++
	first := r.calls == 1
	r.mu.Unlock()
	out := make([]erofs.LayerLease, len(diffIDs))
	for i, d := range diffIDs {
		if first && d == r.available.DiffID {
			out[i] = r.available
			continue
		}
		out[i] = erofs.LayerLease{DiffID: d, Status: erofs.LeaseMissing}
	}
	return out, nil
}

func (r *revokingLeaseIndex) Abandon(_ context.Context, _, _ string, stored []erofs.StoredObject) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.abandonCalls = append(r.abandonCalls, append([]erofs.StoredObject(nil), stored...))
	return len(stored), nil
}

// TestErofsBuildJobRunRenewalFailureAbandonsCompletedBuildsObjects is a full
// integration test of run()'s renewal-failure path: erofs.Build is seeded
// with a real stored layer blob (via pkg/erofs's own Build, bypassing this
// job), then the job under test is given a lease index that reports that
// layer "available" during erofs.Build's own lease (so it is reused) but
// "missing" on the renewal lease run() issues right before reporting BUILT.
// run() must fail without reporting BUILT, and must abandon exactly what
// erofs.Build stored for THIS run (its own inject + meta; never the reused
// layer).
func TestErofsBuildJobRunRenewalFailureAbandonsCompletedBuildsObjects(t *testing.T) {
	conv := realEROFSConverter(t)
	store := newMemObjectStore()
	seedLayer := singleFakeLayer(t)

	seedRes, err := erofs.Build(context.Background(), erofs.BuildParams{
		ArtifactID: "rfs-seed-1", Converter: conv, Layers: []erofs.Layer{seedLayer}, Store: store, WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("seed build: %v", err)
	}
	reusedBlob := seedRes.Manifest.Layers[0]

	reporter, cr := newCapturingReporter(t, nil)
	revoking := &revokingLeaseIndex{available: erofs.LayerLease{
		DiffID: seedLayer.DiffID(), Status: erofs.LeaseAvailable, Blob: reusedBlob,
	}}
	job := newTestErofsBuildJob(t, reporter, revoking, store, oneLayerTarOpen([]erofs.Layer{seedLayer}))
	job.ArtifactID = "rfs-renewal-1"

	err = job.run(context.Background())
	if err == nil {
		t.Fatal("run() = nil, want an error (the renewal lease reports the layer is no longer available)")
	}
	if cr.byStatus("BUILT") != nil {
		t.Fatalf("BUILT must not be reported once renewal fails, got %+v", cr.snapshot())
	}
	if len(revoking.abandonCalls) != 1 {
		t.Fatalf("abandon calls = %d, want 1", len(revoking.abandonCalls))
	}
	stored := revoking.abandonCalls[0]
	roles := map[rootfsmanifest.Role]int{}
	for _, o := range stored {
		roles[o.Role]++
	}
	if roles[rootfsmanifest.RoleLayer] != 0 {
		t.Fatalf("a reused layer must not be abandoned, roles=%+v", roles)
	}
	if roles[rootfsmanifest.RoleInject] != 1 || roles[rootfsmanifest.RoleMeta] != 1 {
		t.Fatalf("expected exactly 1 inject + 1 meta abandoned, roles=%+v", roles)
	}
}
