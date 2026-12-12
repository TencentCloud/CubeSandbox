// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
)

// buildAndStoreRealishCubeBox mirrors what createCubeboxContainer /
// prepareContainerFiles leave on a CubeBox for an EROFS create: a container
// whose Config is the saved copy of the request's image spec
// (makeContainerConfigToSave keeps Image as is) and whose CubeRootfsInfo
// carries the pmem file path EnsurePmemRootfs/prepareContainerFiles compute
// for an ext4-media image (pmem.GetRawImageFilePath(instanceType, imageID)).
// It is added to a real bolt-backed Store and read back, so the test
// exercises the same (de)serialization a restart or a cross-node read does.
func buildAndStoreRealishCubeBox(t *testing.T, id, imageID string) (*cubeboxstore.CubeBox, *cubeboxstore.Store) {
	t.Helper()
	sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{})
	sb.InstanceType = "cubebox"
	c := sb.FirstContainer()
	c.Config = ext4Container(imageID) // the saved copy of the request's container config.
	c.CubeRootfsInfo = &virtiofs.CubeRootfsInfo{
		PmemFile: pmem.GetRawImageFilePath(sb.InstanceType, imageID), // set the way prepareContainerFiles does.
	}

	db, err := utils.NewCubeStoreExt(t.TempDir(), "rootfs-digest-real-store.db", 1, nil)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	store := cubeboxstore.NewStore(db)
	store.Add(sb)

	got, err := store.Get(id)
	require.NoError(t, err)
	return got, store
}

// TestRealishCubeBoxThroughStoreCarriesDigestsIntoAllThreeCatalogBuilders
// builds a sandbox the way the create path leaves it (CubeRootfsInfo.PmemFile
// set by prepareContainerFiles, Config kept by makeContainerConfigToSave),
// round-trips it through a real Store (bolt-backed, like production), and
// checks every catalog builder reads the image's recorded digest from the
// retrieved copy -- not from some in-memory shortcut that a (de)serialize
// round trip could bypass.
func TestRealishCubeBoxThroughStoreCarriesDigestsIntoAllThreeCatalogBuilders(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + repeatByte("a")
	path := pmem.GetRawImageFilePath("cubebox", "erofs-real-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))

	cb, _ := buildAndStoreRealishCubeBox(t, "sb-realish", "erofs-real-1")
	wantDigests := map[string]string{"erofs-real-1": digest}

	// sandboxRootfsManifestDigests itself, on the retrieved copy.
	digests, err := sandboxRootfsManifestDigests(cb)
	require.NoError(t, err)
	require.Equal(t, wantDigests, digests)

	rootfs, err := captureSandboxRootfs(cb)
	require.NoError(t, err)
	require.True(t, rootfs.needsCatalog())

	home := t.TempDir()

	pauseEntry, err := buildPauseSnapshotCatalogEntry(cb, "xfs", "snap-realish-pause0000000001", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: home},
		&storage.CowSnapshotObject{Name: "p-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "p-mem", Kind: storage.CowKindSnapshot},
		rootfs,
	)
	require.NoError(t, err)
	require.Equal(t, wantDigests, pauseEntry.RootfsManifestDigests)

	tplEntry, err := buildTemplateSnapshotCatalogEntry("tpl-realish", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: home},
		&storage.CowSnapshotObject{Name: "t-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "t-mem", Kind: storage.CowKindSnapshot},
		nil, "", rootfs,
	)
	require.NoError(t, err)
	require.Equal(t, wantDigests, tplEntry.RootfsManifestDigests)

	payload := snapshotPayload{rootfs: &storage.CowSnapshotObject{Name: "r-rootfs", Kind: storage.CowKindSnapshot}}
	runtimeEntry, err := buildRuntimeSnapshotCatalogEntry(cb, "xfs", "snap-realish-runtime1", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: home},
		&storage.CowSnapshotObject{Name: "r-rootfs", Kind: storage.CowKindSnapshot},
		payload, rootfs,
	)
	require.NoError(t, err)
	require.Equal(t, wantDigests, runtimeEntry.RootfsManifestDigests)
}

// TestCaptureBeforeDestroyStillCarriesDigestsAfterContainersAreRemoved is the
// cluster regression, driven as close to real as practical: a sandbox built
// and stored the way create leaves it, its rootfs captured while it is
// still whole, then its containers removed exactly the way AppSnapshot's
// Step 5 destroy does (Store.DeleteContainer, which calls
// CubeBox.DeleteContainer on the very box this test holds). The template
// catalog built from the *already captured* rootfs still carries the
// digest. Reading sandboxRootfsManifestDigests fresh on the now-empty box
// documents why: with no annotation it silently yields nothing (empty map,
// no error); with the sandbox marked EROFS it errors instead of being empty.
func TestCaptureBeforeDestroyStillCarriesDigestsAfterContainersAreRemoved(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + repeatByte("a")
	path := pmem.GetRawImageFilePath("cubebox", "erofs-destroy-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))

	cb, store := buildAndStoreRealishCubeBox(t, "sb-destroy-regression", "erofs-destroy-1")
	wantDigests := map[string]string{"erofs-destroy-1": digest}

	// Capture while the sandbox is still whole, the way the fixed call
	// sites do it before Step 5 / before freezing.
	rootfs, err := captureSandboxRootfs(cb)
	require.NoError(t, err)
	require.Equal(t, wantDigests, rootfs.digests)

	// Now destroy it, exactly the way AppSnapshot's Step 5 does: remove
	// every container from the store, which empties this very CubeBox.
	containerIDs := make([]string, 0, len(cb.AllContainers()))
	for id := range cb.AllContainers() {
		containerIDs = append(containerIDs, id)
	}
	require.NotEmpty(t, containerIDs, "test setup: the sandbox must have at least one container to destroy")
	for _, id := range containerIDs {
		store.DeleteContainer(id)
	}
	require.Empty(t, cb.AllContainers(), "test setup: destroy must have emptied the CubeBox AppSnapshot still holds")

	// The already-captured rootfs is unaffected by the destroy: the
	// template catalog it builds still carries the digest.
	home := t.TempDir()
	tplEntry, err := buildTemplateSnapshotCatalogEntry("tpl-destroy-regression", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: home},
		&storage.CowSnapshotObject{Name: "t-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "t-mem", Kind: storage.CowKindSnapshot},
		nil, "", rootfs,
	)
	require.NoError(t, err)
	require.Equal(t, wantDigests, tplEntry.RootfsManifestDigests,
		"capturing before destroy must still carry the digest into the catalog")

	// Reading the digests fresh on the now-empty box is exactly the bug:
	// without the sandbox-level EROFS annotation it silently returns
	// nothing.
	emptyDigests, err := sandboxRootfsManifestDigests(cb)
	require.NoError(t, err)
	require.Empty(t, emptyDigests, "documenting the bug: a destroyed CubeBox has no containers left to find images in")

	// With the sandbox itself marked EROFS, the same read errors instead
	// of silently returning empty -- the annotation check exists for
	// exactly this situation.
	cb.Annotations = map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}
	_, err = sandboxRootfsManifestDigests(cb)
	require.Error(t, err, "a sandbox marked EROFS must error rather than silently report no digests once its containers are gone")
}
