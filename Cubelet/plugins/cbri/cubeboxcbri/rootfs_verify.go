// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// readSnapshotCatalogFn and getLocalSnapshotFn are swapped in tests.
var (
	readSnapshotCatalogFn = storage.ReadSnapshotCatalogAt
	getLocalSnapshotFn    = storage.GetLocalSnapshotFor
)

// verifySnapshotRootfs refuses to restore a memory snapshot onto template
// rootfs images other than the ones it was taken on. The snapshot's catalog
// records the manifest digest of every layered EROFS image it was taken on,
// and each local image's format record must carry the same digest. Only the
// small records are read, so the check costs the same for any image size.
// The catalog is read from the package being restored (also the imported
// copy of a cross-node restore), else from the local catalog index.
//
// A request that maps an EROFS image needs a catalog that records its
// digest; otherwise the rootfs cannot be shown to match and the restore is
// refused. A request on ext4 images only is checked against the package's
// own catalog when it is there, and never looks further: there is nothing to
// compare, and the lookup must not slow ext4 restores down.
func (e *cubeboxInstancePlugin) verifySnapshotRootfs(ctx context.Context, backend, snapshotID, snapBasePath string, imageIDs []string) error {
	if len(imageIDs) == 0 {
		return nil
	}
	erofsImages, err := pmem.EROFSImages(imageIDs, e.getImageFilePath)
	if err != nil {
		return fmt.Errorf("restore snapshot %s: %w", snapshotID, err)
	}
	entry, err := readSnapshotCatalogFn(snapBasePath)
	if (err != nil || entry == nil) && len(erofsImages) == 0 {
		return nil
	}
	if err != nil || entry == nil {
		entry, err = getLocalSnapshotFn(ctx, backend, snapshotID)
	}
	if err != nil || entry == nil {
		return fmt.Errorf("restore snapshot %s: no catalog to check EROFS template rootfs %v against (%v)",
			snapshotID, erofsImages, err)
	}
	for _, id := range erofsImages {
		if entry.RootfsManifestDigests[id] == "" {
			return fmt.Errorf("restore snapshot %s: its catalog records no manifest digest for EROFS template rootfs %s",
				snapshotID, id)
		}
	}
	// Every requested image the snapshot was taken on as EROFS must still be
	// that composite; an image the catalog records but the request does not
	// map plays no part in this restore.
	want := map[string]string{}
	for _, id := range imageIDs {
		if digest := entry.RootfsManifestDigests[id]; digest != "" {
			want[id] = digest
		}
	}
	if err := pmem.VerifyManifestDigests(want, e.getImageFilePath); err != nil {
		return fmt.Errorf("restore snapshot %s: %w", snapshotID, err)
	}
	return nil
}

// requestedTemplateImages returns the ids of the template rootfs images
// (ext4 storage media, which covers layered EROFS) a create request maps.
func requestedTemplateImages(req *cubebox.RunCubeSandboxRequest) []string {
	seen := map[string]bool{}
	var ids []string
	for _, c := range req.GetContainers() {
		img := c.GetImage()
		if img == nil || img.GetStorageMedia() != cubeimages.ImageStorageMediaType_ext4.String() {
			continue
		}
		if id := strings.TrimSpace(img.GetImage()); id != "" && !seen[id] && pathutil.ValidateSafeID(id) == nil {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}
