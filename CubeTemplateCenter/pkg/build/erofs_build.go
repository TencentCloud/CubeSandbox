// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

// erofsInjectPaths are the rootfs paths the inject layer is computed from:
// every CA bundle and anchor location the CubeEgress CA bake knows, the envd
// binary, and /etc/passwd, which the template user is resolved against. The
// inject layer holds what the injection changes there, the same changes the
// ext4 build makes in the exported rootfs. Changing this list changes the
// inject layer, so it must come with a rootfsmanifest.ProcessingVersion bump.
var erofsInjectPaths = []string{
	"etc/ssl",
	"etc/pki",
	"etc/ca-certificates",
	"usr/local/share/ca-certificates",
	strings.TrimPrefix(constants.CubeEnvdInImagePath, "/"),
	"etc/passwd",
}

// erofsInjectProbes are the paths this build's injection actually reads or
// writes: the CA bake targets when a CA is baked, the envd binary when one is
// injected, and /etc/passwd when a template user is resolved. A build fails
// when one of them reaches, through a symbolic or hard link, content outside
// erofsInjectPaths (for example a trust store that links into /nix/store or
// /var/lib/ca-certificates): the partial rootfs the inject layer is computed
// from does not hold that content. Paths the build does not touch are not
// checked, so such an image still builds when nothing is injected there. See
// erofs.InjectSpec.
func erofsInjectProbes(bakeCA, injectEnvd, resolveUser bool) []string {
	var probes []string
	if bakeCA {
		probes = append(probes, cube_egress_ca.TargetPaths()...)
	}
	if injectEnvd {
		probes = append(probes, strings.TrimPrefix(constants.CubeEnvdInImagePath, "/"))
	}
	if resolveUser {
		probes = append(probes, "etc/passwd")
	}
	return probes
}

// requestsTemplateUser reports whether resolving the template user may read
// the image's /etc/passwd: the request sets any of the user fields. It is a
// superset of what templatecenter.ResolveTemplateUserFromRootfs acts on, so a
// change there cannot leave the file unchecked.
func requestsTemplateUser(req *types.CreateTemplateFromImageReq) bool {
	if req == nil || req.ContainerOverrides == nil || req.ContainerOverrides.SecurityContext == nil {
		return false
	}
	sc := req.ContainerOverrides.SecurityContext
	return sc.RunAsUser != nil || sc.RunAsGroup != nil || sc.RunAsUsername != ""
}

// isEROFSRequest reports whether the build request asks for a layered EROFS
// rootfs.
func isEROFSRequest(req *types.CreateTemplateFromImageReq) bool {
	return req != nil && strings.EqualFold(strings.TrimSpace(req.RootfsFormat), templatecenter.RootfsFormatEROFS)
}

// isEROFSArtifactRow reports whether an artifact row is a layered EROFS
// artifact. Its Ext4SHA256 holds a layout digest, never a file hash, so it
// must never be fed to the ext4 paths (upload hash, reuse check, delete).
func isEROFSArtifactRow(a *models.RootfsArtifact) bool {
	if a == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.RootfsFormat), templatecenter.RootfsFormatEROFS) ||
		rootfsmanifest.IsLayoutDigest(strings.TrimSpace(a.Ext4SHA256))
}

// resolveBuildRootfsFormat decides, before the fingerprint is computed, the
// rootfs format this build produces. A layered EROFS rootfs needs per-layer
// access to the image; the docker engine source only exports the merged
// rootfs, so an EROFS request on it builds ext4. The request is rewritten to
// the format actually built, because the fingerprint hashes it: an ext4
// artifact must never carry an EROFS fingerprint. note explains a fallback.
func resolveBuildRootfsFormat(req *types.CreateTemplateFromImageReq, mode image.ExportMode) (format, note string) {
	if !isEROFSRequest(req) {
		return templatecenter.RootfsFormatExt4, ""
	}
	if !image.SupportsPerLayerAccess(mode) {
		req.RootfsFormat = templatecenter.RootfsFormatExt4
		return templatecenter.RootfsFormatExt4, fmt.Sprintf(
			"rootfs format erofs was requested, but the %s image source cannot be read layer by layer; building ext4 "+
				"(use the native or dockerless image source to build layered EROFS)", mode.Name())
	}
	return templatecenter.RootfsFormatEROFS, ""
}

// The converter is probed once per process (ProbeEROFSConverter, at startup);
// a build that needs EROFS without it fails.
var (
	erofsConverterOnce sync.Once
	erofsConverterInst *erofs.Converter
	erofsConverterErr  error
	// newEROFSConverter is a seam so tests can stub the probe.
	newEROFSConverter = erofs.NewConverter
)

// ProbeEROFSConverter checks once whether this process can build layered
// EROFS rootfs: mkfs.erofs must be the pinned erofs-utils release. Without
// it, builds that need EROFS fail with the probe's error.
func ProbeEROFSConverter(ctx context.Context) (*erofs.Converter, error) {
	erofsConverterOnce.Do(func() {
		erofsConverterInst, erofsConverterErr = newEROFSConverter(ctx, tcconfig.MkfsEROFS())
		if erofsConverterErr != nil {
			log.G(ctx).Warnf("layered EROFS builds are unavailable: %v", erofsConverterErr)
			return
		}
		log.G(ctx).Infof("layered EROFS builds available: %s (converter %s)", erofsConverterInst.Path(), erofsConverterInst.ID())
	})
	return erofsConverterInst, erofsConverterErr
}

// erofsObjectStore adapts the artifact store client to erofs.ObjectStore.
type erofsObjectStore struct {
	client *s3store.Client
}

func (s erofsObjectStore) PutIfNotExists(ctx context.Context, key string, r io.Reader, size int64, sha256Hex string) error {
	_, err := s.client.PutKeyIfNotExists(ctx, key, r, size, sha256Hex)
	return err
}

func (s erofsObjectStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.client.GetKey(ctx, key)
	if err != nil {
		return nil, err
	}
	return obj.Body, nil
}

func (s erofsObjectStore) Stat(ctx context.Context, key string) (int64, string, error) {
	info, err := s.client.StatKey(ctx, key)
	if err != nil {
		return 0, "", err
	}
	return info.Size, info.SHA256, nil
}

// erofsBlobCache returns the process-wide layer blob cache, or nil when it is
// disabled or unusable (builds then fetch reused blobs from the store).
var (
	erofsBlobCacheOnce sync.Once
	erofsBlobCacheInst *erofs.BlobCache
)

func sharedEROFSBlobCache(logger *cubelog.Entry) *erofs.BlobCache {
	erofsBlobCacheOnce.Do(func() {
		ratio := tcconfig.EROFSBlobCacheMaxDiskRatio()
		if ratio == 0 {
			logger.Infof("EROFS layer blob cache disabled")
			return
		}
		dir := tcconfig.EROFSBlobCacheDir()
		if dir == "" {
			dir = filepath.Join(image.ArtifactWorkRootDir(), "erofs-blob-cache")
		}
		cache, err := erofs.NewBlobCache(dir, ratio)
		if err != nil {
			logger.Warnf("EROFS layer blob cache unavailable, reused layers are fetched per build: %v", err)
			return
		}
		cache.StartReclaim(context.Background(), erofs.DefaultBlobCacheReclaimInterval)
		erofsBlobCacheInst = cache
	})
	return erofsBlobCacheInst
}

// erofsBlobRecords is CubeMaster's blob table as an EROFS build sees it.
type erofsBlobRecords interface {
	erofs.LayerIndex
	Abandon(ctx context.Context, artifactID, converterID string, stored []erofs.StoredObject) (int, error)
}

// erofsBuildJob is one layered EROFS artifact build of a job.
type erofsBuildJob struct {
	JobID       string
	ArtifactID  string
	Fingerprint string
	Request     *types.CreateTemplateFromImageReq
	Source      *image.PreparedSource
	Converter   *erofs.Converter
	Store       erofs.ObjectStore
	Backend     string
	Blobs       erofsBlobRecords
	Cache       *erofs.BlobCache
	Envd        *templatecenter.EnvdInjectionPayload
	CAPEM       []byte
	CAFP        string
	WorkDir     string
	Reporter    *Reporter
	Logger      *cubelog.Entry
	// openImage opens the image layer by layer; a seam for tests.
	openImage func(ctx context.Context, source *image.PreparedSource, workDir string) ([]erofs.Layer, func(), error)
	// onLayersRead runs once the image layers will not be read any more.
	onLayersRead func(ok bool)
}

// openSourceLayers opens the image of source layer by layer.
func openSourceLayers(ctx context.Context, source *image.PreparedSource, workDir string) ([]erofs.Layer, func(), error) {
	img, err := image.OpenLayeredImage(ctx, source, workDir)
	if err != nil {
		return nil, nil, err
	}
	layers := make([]erofs.Layer, len(img.Layers))
	for i, l := range img.Layers {
		layers[i] = l
	}
	return layers, img.Close, nil
}

// run converts and stores every object, then reports BUILT with the
// manifest. Any failure fails the job; it never falls back to ext4. The
// objects a failed build stored are handed to CubeMaster's blob GC.
func (j *erofsBuildJob) run(ctx context.Context) error {
	if err := os.MkdirAll(j.WorkDir, 0o755); err != nil {
		return j.fail(ctx, fmt.Errorf("create EROFS work dir: %w", err))
	}
	defer func() {
		if err := os.RemoveAll(j.WorkDir); err != nil {
			j.Logger.Warnf("remove EROFS work dir %s: %v", j.WorkDir, err)
		}
	}()
	open := j.openImage
	if open == nil {
		open = openSourceLayers
	}
	layers, closeImage, err := open(ctx, j.Source, j.WorkDir)
	if err != nil {
		j.layersRead(false)
		return j.fail(ctx, fmt.Errorf("open image layers: %w", err))
	}
	var closeOnce sync.Once
	closeLayers := func() {
		if closeImage != nil {
			closeOnce.Do(closeImage)
		}
	}
	defer closeLayers()

	var (
		caResult     cube_egress_ca.Result
		resolvedUser *templatecenter.ResolvedTemplateUser
	)
	res, err := erofs.Build(ctx, erofs.BuildParams{
		ArtifactID:       j.ArtifactID,
		Converter:        j.Converter,
		Layers:           layers,
		Inject:           j.injectSpec(&caResult, &resolvedUser),
		Store:            j.Store,
		Index:            j.Blobs,
		Cache:            j.Cache,
		WorkDir:          j.WorkDir,
		LayerConcurrency: tcconfig.EROFSLayerConcurrency(),
		DeletingPoll:     tcconfig.EROFSDeletingBlobPoll(),
		DeletingWait:     tcconfig.EROFSDeletingBlobWait(),
		Logf:             j.Logger.Infof,
	})
	j.layersRead(err == nil)
	closeLayers()
	if err != nil {
		var be *erofs.BuildError
		if errors.As(err, &be) {
			j.abandon(ctx, be.Stored)
		}
		return j.fail(ctx, err)
	}
	if j.Envd != nil {
		j.Envd.ReleaseData()
	}
	// From here on every failure leaves objects no artifact will name, so
	// each one hands them to the blob GC. The payload is assembled first so
	// none of its errors can slip past that.
	payload, err := j.builtPayload(res, caResult, resolvedUser)
	if err != nil {
		j.abandon(ctx, res.Stored)
		return j.fail(ctx, err)
	}
	// Renew the hold on the reused layers right before reporting: a lease
	// that expired during a long build would leave them to the blob GC.
	if err := j.renewReusedLeases(ctx, res.ReusedDiffIDs); err != nil {
		j.abandon(ctx, res.Stored)
		return j.fail(ctx, err)
	}
	if err := sendBuiltReport(ctx, j.Reporter, j.JobID, j.ArtifactID, payload, j.Logger); err != nil {
		if IsReportRejected(err) {
			// CubeMaster failed the job for good and will never register
			// this artifact; replaying the report cannot change that.
			j.abandon(ctx, res.Stored)
		}
		return err
	}
	j.Logger.Infof("EROFS template build completed: artifact_id=%s manifest=%s layers=%d reused=%d converted=%d composite_size=%d",
		j.ArtifactID, res.Digest, len(res.Manifest.Layers), res.ReusedLayers, res.ConvertedLayers, res.Manifest.CompositeSize)
	return nil
}

func (j *erofsBuildJob) layersRead(ok bool) {
	if j.onLayersRead != nil {
		j.onLayersRead(ok)
		j.onLayersRead = nil
	}
}

// injectSpec runs, on the partial rootfs the inject layer is computed from,
// what the ext4 build runs on the exported rootfs: resolve the template user
// against /etc/passwd, inject envd, bake the CubeEgress CA. The CA bake
// result and the resolved user are written to caResult and resolvedUser.
func (j *erofsBuildJob) injectSpec(caResult *cube_egress_ca.Result, resolvedUser **templatecenter.ResolvedTemplateUser) erofs.InjectSpec {
	return erofs.InjectSpec{
		Paths: erofsInjectPaths,
		Probe: erofsInjectProbes(len(j.CAPEM) > 0, j.Envd != nil, requestsTemplateUser(j.Request)),
		Apply: func(ctx context.Context, dir string) error {
			user, err := templatecenter.ResolveTemplateUserFromRootfs(dir, j.Request)
			if err != nil {
				return fmt.Errorf("resolve template user: %w", err)
			}
			if user != nil {
				if !user.InPasswd {
					j.Logger.Warnf("template user uid %d has no /etc/passwd entry in the image; running with gid %d and HOME=/", user.UID, user.GID)
				}
				j.Logger.Infof("template user resolved: uid=%d gid=%d", user.UID, user.GID)
			}
			*resolvedUser = user
			if _, err := templatecenter.InjectEnvdPayloadIntoRootfs(ctx, dir, j.Envd); err != nil {
				return err
			}
			res, err := ApplyCubeEgressCAToRootfs(ctx, dir, j.CAPEM, j.CAFP)
			*caResult = res
			return err
		},
	}
}

// renewReusedLeases leases the reused layers again and checks that every one
// is still stored. CubeMaster checks the same when it registers the
// artifact; failing here keeps the job from reaching BUILT for nothing.
func (j *erofsBuildJob) renewReusedLeases(ctx context.Context, diffIDs []string) error {
	if j.Blobs == nil || len(diffIDs) == 0 {
		return nil
	}
	for start := 0; start < len(diffIDs); start += rootfsBlobBatch {
		batch := diffIDs[start:min(start+rootfsBlobBatch, len(diffIDs))]
		leases, err := j.Blobs.Lease(ctx, j.Converter.ID(), batch)
		if err != nil {
			return fmt.Errorf("renew the lease of reused layer blobs: %w", err)
		}
		if len(leases) != len(batch) {
			return fmt.Errorf("renew the lease of reused layer blobs: %d results for %d layers", len(leases), len(batch))
		}
		for i, l := range leases {
			if l.DiffID != batch[i] {
				return fmt.Errorf("renew the lease of reused layer blobs: result %d is for %s, want %s", i, l.DiffID, batch[i])
			}
			if l.Status != erofs.LeaseAvailable {
				return fmt.Errorf("%w: reused layer %s is %s; build the template again",
					erofs.ErrLayerBlobDeleting, l.DiffID, l.Status)
			}
		}
	}
	return nil
}

// builtPayload assembles the BUILT report of the artifact.
func (j *erofsBuildJob) builtPayload(res *erofs.BuildResult, caResult cube_egress_ca.Result, resolvedUser *templatecenter.ResolvedTemplateUser) (map[string]any, error) {
	encoded, err := res.Manifest.Marshal()
	if err != nil {
		return nil, fmt.Errorf("encode rootfs manifest: %w", err)
	}
	configJSON, err := imageConfigWithCABundle(j.Source.ConfigJSON, caResult.BundlePath)
	if err != nil {
		return nil, err
	}
	payload := builtReportBase(j.ArtifactID, j.Fingerprint, j.Source, configJSON, caResult)
	addEROFSReportFields(payload, j.Backend, string(encoded), res.Digest, res.ReusedDiffIDs)
	if resolvedUser != nil {
		payload["resolved_user"] = resolvedUser
	}
	return payload, nil
}

// addEROFSReportFields adds what a BUILT report of a layered EROFS artifact
// carries instead of the ext4 image fields.
func addEROFSReportFields(payload map[string]any, backend, manifest, manifestDigest string, reusedDiffIDs []string) {
	payload["storage_backend"] = backend
	payload["rootfs_format"] = templatecenter.RootfsFormatEROFS
	payload["rootfs_manifest"] = manifest
	payload["rootfs_manifest_digest"] = manifestDigest
	if reusedDiffIDs == nil {
		reusedDiffIDs = []string{}
	}
	payload["reused_diff_ids"] = reusedDiffIDs
}

// abandon hands the objects a failed build stored to CubeMaster's blob GC.
// The build context may be what failed; recording must still happen.
func (j *erofsBuildJob) abandon(ctx context.Context, stored []erofs.StoredObject) {
	if j.Blobs == nil || len(stored) == 0 {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	n, err := j.Blobs.Abandon(rctx, j.ArtifactID, j.Converter.ID(), stored)
	if err != nil {
		j.Logger.Warnf("EROFS build %s failed; handing its stored objects to the blob GC failed after %d of them: %v", j.ArtifactID, n, err)
		return
	}
	j.Logger.Infof("EROFS build %s failed; its %d stored object(s) wait for the blob GC", j.ArtifactID, n)
}

func (j *erofsBuildJob) fail(ctx context.Context, err error) error {
	errMsg := fmt.Sprintf("build EROFS rootfs fail: %v", err)
	j.Logger.Errorf("%s", errMsg)
	if rerr := j.Reporter.Report(ctx, j.JobID, map[string]any{
		"status":        templatecenter.JobStatusFailed,
		"phase":         templatecenter.JobPhaseBuildingExt4,
		"progress":      100,
		"error_message": errMsg,
	}); rerr != nil {
		j.Logger.Warnf("report FAILED status fail: %v", rerr)
	}
	return fmt.Errorf("build EROFS rootfs: %w", err)
}

// runEROFSBuildLocked is the EROFS half of runBuildLocked: it checks what an
// EROFS build needs, builds and reports.
func runEROFSBuildLocked(
	ctx context.Context,
	jobID string,
	req *types.CreateTemplateFromImageReq,
	artifactID string,
	fingerprint string,
	source *image.PreparedSource,
	reporter *Reporter,
	caPEM []byte,
	caFingerprint string,
	envdPayload *templatecenter.EnvdInjectionPayload,
	pullProgress *pullProgressSink,
	pullProgressFlushed bool,
	s3CfgEnabled bool,
	s3Client *s3store.Client,
	logger *cubelog.Entry,
) error {
	job := &erofsBuildJob{
		JobID: jobID, ArtifactID: artifactID, Fingerprint: fingerprint, Request: req, Source: source,
		Envd: envdPayload, CAPEM: caPEM, CAFP: caFingerprint, Reporter: reporter, Logger: logger,
		WorkDir: filepath.Join(image.ArtifactWorkRootDir(), artifactID),
	}
	flushPull := func(ok bool) {
		if pullProgress != nil && !pullProgressFlushed {
			pullProgress.flush(ok)
			pullProgressFlushed = true
		}
	}
	job.onLayersRead = flushPull
	if !s3CfgEnabled || s3Client == nil {
		flushPull(false)
		return job.fail(ctx, errors.New("a layered EROFS rootfs needs an artifact object store: set CUBE_ARTIFACT_STORE_BACKEND to s3 (with CUBE_S3_*) or fs"))
	}
	conv, err := ProbeEROFSConverter(ctx)
	if err != nil {
		flushPull(false)
		return job.fail(ctx, fmt.Errorf("this CubeTemplateCenter cannot build layered EROFS rootfs: %w", err))
	}
	job.Converter = conv
	job.Store = erofsObjectStore{client: s3Client}
	job.Backend = s3Client.BackendName()
	job.Blobs = newRootfsBlobClient()
	job.Cache = sharedEROFSBlobCache(logger)

	reportPhase := func(phase string, progress int) {
		if err := reporter.Report(ctx, jobID, map[string]any{
			"status":   templatecenter.JobStatusRunning,
			"phase":    phase,
			"progress": progress,
		}); err != nil {
			logger.Warnf("report %s phase fail: %v", phase, err)
		}
	}
	reportPhase(templatecenter.JobPhaseBuildingExt4, 40)
	if pullProgress != nil {
		ctx = buildstep.WithReporter(ctx, pullProgress.onBuildStep)
		defer pullProgress.clearLive()
	}
	return job.run(ctx)
}

// erofsArtifactDataExists checks that a READY EROFS artifact can be reused:
// its blobs, by its composition (the artifact's blob links and the blob
// rows they name), are all recorded and not being deleted, and every object
// is still in the store.
func erofsArtifactDataExists(ctx context.Context, db *gorm.DB, artifact *models.RootfsArtifact, store erofs.ObjectStore) (string, bool) {
	if store == nil {
		return "no artifact object store configured", false
	}
	m, err := rootfsmanifest.Parse([]byte(artifact.RootfsManifest))
	if err != nil {
		return fmt.Sprintf("rootfs manifest unreadable: %v", err), false
	}
	if db == nil {
		return "no database to read the artifact composition from", false
	}
	var links []models.RootfsArtifactBlob
	if err := db.WithContext(ctx).Table(constants.RootfsArtifactBlobTableName).
		Where("artifact_id = ?", artifact.ArtifactID).Order("blob_index ASC").Find(&links).Error; err != nil {
		return fmt.Sprintf("read artifact composition: %v", err), false
	}
	extents := m.Extents()
	if len(links) != len(extents) {
		return fmt.Sprintf("artifact composition lists %d blobs, manifest has %d", len(links), len(extents)), false
	}
	keys := make([]string, 0, len(links))
	for _, l := range links {
		keys = append(keys, l.BlobKey)
	}
	var blobs []models.RootfsBlob
	if err := db.WithContext(ctx).Table(constants.RootfsBlobTableName).
		Where("blob_key IN ?", slices.Compact(slices.Sorted(slices.Values(keys)))).Find(&blobs).Error; err != nil {
		return fmt.Sprintf("read artifact blobs: %v", err), false
	}
	byKey := make(map[string]models.RootfsBlob, len(blobs))
	for _, b := range blobs {
		byKey[b.BlobKey] = b
	}
	checked := map[string]bool{}
	for i, l := range links {
		b, ok := byKey[l.BlobKey]
		switch {
		case !ok:
			return fmt.Sprintf("blob %s of the composition has no record", l.BlobKey), false
		case b.Status == templatecenter.RootfsBlobStatusDeleting:
			return fmt.Sprintf("blob %s is being deleted", l.BlobKey), false
		case l.BlobIndex != i || b.ObjectKey != extents[i].Blob.ObjectKey:
			return fmt.Sprintf("composition entry %d (%s) does not match the manifest", i, l.BlobKey), false
		}
		if checked[b.ObjectKey] {
			continue
		}
		checked[b.ObjectKey] = true
		size, _, err := store.Stat(ctx, b.ObjectKey)
		switch {
		case blobstore.IsNotExist(err):
			return fmt.Sprintf("object %s missing", b.ObjectKey), false
		case err != nil:
			return fmt.Sprintf("stat object %s: %v", b.ObjectKey, err), false
		case size != b.CompressedSizeBytes:
			return fmt.Sprintf("object %s is %d bytes, its record says %d", b.ObjectKey, size, b.CompressedSizeBytes), false
		}
	}
	return "erofs manifest " + artifact.RootfsManifestDigest, true
}

// reportExistingEROFSArtifact reports BUILT for a READY EROFS artifact this
// job reuses: its own manifest, with every layer as reused.
func reportExistingEROFSArtifact(
	ctx context.Context,
	jobID string,
	existing *models.RootfsArtifact,
	fingerprint string,
	source *image.PreparedSource,
	reporter *Reporter,
	caPEM []byte,
	caFingerprint string,
	logger *cubelog.Entry,
) error {
	m, err := rootfsmanifest.Parse([]byte(existing.RootfsManifest))
	if err != nil {
		return fmt.Errorf("reuse EROFS artifact %s: %w", existing.ArtifactID, err)
	}
	encoded, err := m.Marshal()
	if err != nil {
		return err
	}
	digest, err := m.Digest()
	if err != nil {
		return err
	}
	reusedSource := *source
	if existing.ImageConfigJSON != "" {
		reusedSource.ConfigJSON = existing.ImageConfigJSON
	}
	var reused []string
	for _, l := range m.Layers {
		reused = append(reused, l.DiffID)
	}
	reused = slices.Compact(slices.Sorted(slices.Values(reused)))
	payload := builtReportBase(existing.ArtifactID, fingerprint, &reusedSource, reusedSource.ConfigJSON, cube_egress_ca.Result{
		Baked:       len(caPEM) > 0,
		Fingerprint: caFingerprint,
	})
	addEROFSReportFields(payload, existing.StorageBackend, string(encoded), digest, reused)
	return sendBuiltReport(ctx, reporter, jobID, existing.ArtifactID, payload, logger)
}
