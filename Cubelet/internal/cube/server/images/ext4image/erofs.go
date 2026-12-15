// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ext4image

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images/erofsimage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// rootfsPreparer prepares a layered EROFS composite image.
type rootfsPreparer interface {
	Prepare(ctx context.Context, req erofsimage.Request) error
}

// newEROFSPreparer is swapped in tests: real reflinks need XFS.
var newEROFSPreparer = func(blobDir string) rootfsPreparer {
	return &erofsimage.Preparer{BlobDir: blobDir}
}

var (
	imageInUseMu sync.RWMutex
	imageInUse   ArtifactInUseFunc
)

// SetImageInUseChecker installs the node's check whether a sandbox uses an
// artifact. Without it a half-built EROFS image is never removed.
func SetImageInUseChecker(f ArtifactInUseFunc) {
	imageInUseMu.Lock()
	defer imageInUseMu.Unlock()
	imageInUse = f
}

func currentImageInUse() ArtifactInUseFunc {
	imageInUseMu.RLock()
	defer imageInUseMu.RUnlock()
	return imageInUse
}

var errNoManifestURL = errors.New("EROFS rootfs manifest url is empty")

// isEROFSRootfs reports whether CubeMaster distributed the artifact as
// layered EROFS. The format comes from the annotation, never from a file.
func isEROFSRootfs(spec *cubeimages.ImageSpec) bool {
	if spec == nil {
		return false
	}
	format := strings.TrimSpace(spec.GetAnnotations()[constants.MasterAnnotationRootfsFormat])
	return strings.EqualFold(format, pmem.FsTypeErofs)
}

// EROFSBlobDir holds the verified blobs of every EROFS artifact of an
// instance type, next to the artifact directories so that reflinks work.
func EROFSBlobDir(instanceType string) string {
	return filepath.Join(pmem.GetPmemBasePath(instanceType), erofsimage.BlobDirName)
}

// ensureEROFSRootfs prepares imagePath from the artifact's rootfs manifest:
// only the blobs the node lacks are downloaded through CubeMaster, then they
// are reflinked into the composite image. The caller holds the image lock.
//
// It never touches the ext4 download, its direct URL or its sha256: those
// annotations are absent or meaningless for an EROFS artifact. Failures
// classify like the ext4 download: a source answering 404 or 410, or a spec
// without a manifest URL, is a plain error; a caller that gave up too;
// anything else, including a manifest digest mismatch and a full disk, is
// RootfsUnavailable so the scheduler tries another node.
func ensureEROFSRootfs(ctx context.Context, instanceType, imagePath string, spec *cubeimages.ImageSpec) error {
	annotations := spec.GetAnnotations()
	manifestURL := strings.TrimSpace(annotations[constants.MasterAnnotationRootfsManifestURL])
	if manifestURL == "" {
		return fmt.Errorf("pmem file %s: %w", imagePath, errNoManifestURL)
	}
	req := erofsimage.Request{
		ManifestURL:    rewriteDownloadHost(manifestURL, cubeMasterHTTPAddr()),
		Token:          strings.TrimSpace(annotations[constants.MasterAnnotationRootfsArtifactToken]),
		ExpectedDigest: strings.TrimSpace(annotations[constants.MasterAnnotationRootfsManifestDigest]),
		ImagePath:      imagePath,
	}
	if check := currentImageInUse(); check != nil {
		artifactID := filepath.Base(filepath.Dir(imagePath))
		req.InUse = func() (bool, error) { return check(artifactID) }
	}
	start := time.Now()
	err := newEROFSPreparer(EROFSBlobDir(instanceType)).Prepare(ctx, req)
	if err == nil {
		log.G(ctx).Debugf("EROFS rootfs %s ready in %s", filepath.Base(imagePath), time.Since(start))
		return nil
	}
	if ctx.Err() != nil || erofsimage.Unobtainable(err) {
		return fmt.Errorf("prepare EROFS rootfs %s: %v", imagePath, err)
	}
	return rootfsUnavailable("prepare EROFS rootfs %s: %v", imagePath, err)
}

// reclaimEROFSBlobsFn is swapped in tests.
var reclaimEROFSBlobsFn = ReclaimEROFSBlobs

// ReclaimEROFSBlobs deletes the EROFS blobs of an instance type that no
// composite image left on the node was built from, and the temporary files
// of interrupted downloads and compositions. Images still in place, those of
// running and paused sandboxes included, keep their blobs.
func ReclaimEROFSBlobs(ctx context.Context, instanceType string) ([]string, error) {
	p := &erofsimage.Preparer{BlobDir: EROFSBlobDir(instanceType)}
	return p.Reclaim(ctx, pmem.GetPmemBasePath(instanceType))
}

// reclaimTimeout bounds one background reclaim, waiting for running
// prepares included; a reclaim that does not get its turn runs on the next
// occasion.
var reclaimTimeout = 10 * time.Minute

var (
	reclaimMu      sync.Mutex
	reclaimRunning = map[string]bool{}
	reclaimAgain   = map[string]bool{}
)

// ScheduleEROFSBlobReclaim reclaims the EROFS blobs of an instance type in
// the background. Requests that arrive while one runs are coalesced into one
// more pass, so a burst of artifact deletions costs at most two scans.
func ScheduleEROFSBlobReclaim(instanceType string) {
	reclaimMu.Lock()
	defer reclaimMu.Unlock()
	if reclaimRunning[instanceType] {
		reclaimAgain[instanceType] = true
		return
	}
	reclaimRunning[instanceType] = true
	go runEROFSBlobReclaim(instanceType)
}

func runEROFSBlobReclaim(instanceType string) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), reclaimTimeout)
		removed, err := reclaimEROFSBlobsFn(ctx, instanceType)
		cancel()
		if err != nil {
			log.G(ctx).Warnf("EROFS blob reclaim for %s: %v", instanceType, err)
		}
		if len(removed) > 0 {
			log.G(ctx).Infof("EROFS blob reclaim for %s removed %d files", instanceType, len(removed))
		}
		reclaimMu.Lock()
		if !reclaimAgain[instanceType] {
			delete(reclaimRunning, instanceType)
			reclaimMu.Unlock()
			return
		}
		delete(reclaimAgain, instanceType)
		reclaimMu.Unlock()
	}
}
