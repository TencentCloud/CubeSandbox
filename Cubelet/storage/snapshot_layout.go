// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const (
	// SnapshotKindNormal is the on-disk directory for ordinary snapshots.
	SnapshotKindNormal = "snapshots"
	// SnapshotKindPause is the on-disk directory for pause temporary snapshots.
	SnapshotKindPause = "pause-snapshots"
	// SnapshotMetadataDir holds catalog.json, sandbox_spec.json, hypervisor state.
	SnapshotMetadataDir = "metadata"
	// SnapshotObjectsDir is the XFS cubecow object pool (files, not metadata).
	SnapshotObjectsDir = "objects"
	// legacyReflinkDirName is the pre-refactor cubecow reflink pool
	// (<work>/cubecow-reflink). Current objects live under xfs/objects.
	legacyReflinkDirName  = "cubecow-reflink"
	reflinkVolumesDirName = "volumes"
)

// CubeletStorageWorkPath is Cubelet storage's on-disk work directory
// (config data_path, typically /data/cubelet/storage).
func CubeletStorageWorkPath() string {
	if localStorage != nil && localStorage.config != nil {
		if p := strings.TrimSpace(localStorage.config.DataPath); p != "" {
			return filepath.Clean(stripStoragePluginDataDir(p))
		}
		if p := strings.TrimSpace(localStorage.config.RootPath); p != "" {
			return filepath.Clean(p)
		}
	}
	return filepath.Join(constants.CubeConfigBasePath, "storage")
}

func stripStoragePluginDataDir(dataPath string) string {
	pluginDir := fmt.Sprintf("%v.%v", constants.InternalPlugin, constants.StorageID)
	if filepath.Base(dataPath) == pluginDir {
		return filepath.Dir(dataPath)
	}
	return dataPath
}

func normalizeSnapshotKind(kind string) string {
	if strings.TrimSpace(kind) == SnapshotKindPause ||
		strings.EqualFold(strings.TrimSpace(kind), CatalogKindPauseSnapshot) {
		return SnapshotKindPause
	}
	return SnapshotKindNormal
}

func backendDirName(backend string) string {
	normalized, err := cow.NormalizeBackend(backend)
	if err == nil && normalized == cow.BackendCubestor {
		return cow.BackendCubestor
	}
	return cow.BackendXFS
}

// BackendStorageRoot is <work>/xfs, and [JFSStorageRoot] on the JuiceFS mount
// for jfs.
//
// Cubestor captures package metadata on the local data disk, then publishes an atomic
// shared copy. Catalog lookup prefers local packages and falls back to shared.
func BackendStorageRoot(backend string) string {
	if isJFSBackend(backend) {
		return JFSStorageRoot()
	}
	if isCubestorBackend(backend) {
		return CubestorLocalStorageRoot()
	}
	return filepath.Join(CubeletStorageWorkPath(), backendDirName(backend))
}

// RemoteSnapshotBackend reports whether snapshot publication has asynchronous
// remote readiness. JFS waits for writeback staging to drain even though every
// node already sees the shared namespace; cubestor merges the local overlay into
// the shared image in the background.
func RemoteSnapshotBackend(backend string) bool {
	return backend == cow.BackendJFS || backend == cow.BackendCubestor
}

// SandboxObjectNamePrefix is what every disk minted for a sandbox is named
// after. Ownership is decided on this prefix, so a disk that belongs to a
// sandbox must be named through the helpers below and nothing else may be.
func SandboxObjectNamePrefix(sandboxID string) string {
	return fmt.Sprintf("sb-%s-", strings.TrimSpace(sandboxID))
}

// SandboxRootfsName is the private rootfs a sandbox runs on, however it was
// produced. The name is what destroy keys on.
func SandboxRootfsName(sandboxID string, gen uint32) string {
	return fmt.Sprintf("%srootfs-gen%d", SandboxObjectNamePrefix(sandboxID), gen)
}

// SandboxMemoryName is the private memory image a restore owns.
func SandboxMemoryName(sandboxID string) string {
	return SandboxObjectNamePrefix(sandboxID) + "memory"
}

// SnapshotKindRoot is <work>/<backend>/{snapshots|pause-snapshots}.
func SnapshotKindRoot(backend, kind string) string {
	return filepath.Join(BackendStorageRoot(backend), normalizeSnapshotKind(kind))
}

// SnapshotHome is <kind-root>/<snapshotID>.
func SnapshotHome(backend, kind, snapshotID string) string {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return ""
	}
	// Template builds already publish synchronously; retain their shared layout.
	if isCubestorBackend(backend) && strings.HasPrefix(snapshotID, "tpl-") {
		return filepath.Join(CubestorSharedRoot(), normalizeSnapshotKind(kind), snapshotID)
	}
	return filepath.Join(SnapshotKindRoot(backend, kind), snapshotID)
}

// SnapshotMetaDir is <home>/metadata.
func SnapshotMetaDir(backend, kind, snapshotID string) string {
	return filepath.Join(SnapshotHome(backend, kind, snapshotID), SnapshotMetadataDir)
}

// XFSObjectsDir is <work>/xfs/objects (cubecow reflink pool).
func XFSObjectsDir() string {
	return filepath.Join(BackendStorageRoot(cow.BackendXFS), SnapshotObjectsDir)
}

// EnsureSnapshotPackage creates the on-disk metadata dir for one snapshot home.
func EnsureSnapshotPackage(backend, home string) error {
	home = strings.TrimSpace(home)
	if home == "" {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(filepath.Join(home, SnapshotMetadataDir), 0o755); err != nil {
		return err
	}
	return nil
}

// IsCubestorBackend reports whether backend names the Cubestor CoW backend.
func IsCubestorBackend(backend string) bool {
	return isCubestorBackend(backend)
}

func catalogKindRoots(backend string) []string {
	roots := []string{
		SnapshotKindRoot(backend, SnapshotKindNormal),
		SnapshotKindRoot(backend, SnapshotKindPause),
	}
	if isCubestorBackend(backend) {
		roots = append(roots, filepath.Join(CubestorSharedRoot(), SnapshotKindNormal), filepath.Join(CubestorSharedRoot(), SnapshotKindPause))
	}
	return roots
}

// EnsureShimSpecDirLink exposes <home>/<specDir> for the installed shim, which
// always loads {base}/{cpu}C{mem}M/metadata.json. Package files stay under
// metadata/; the link is relative so the home can be renamed.
func EnsureShimSpecDirLink(home, specDir string) error {
	ok, err := inspectShimSpecDirLink(home, specDir)
	if err != nil || ok {
		return err
	}
	return os.Symlink(SnapshotMetadataDir, filepath.Join(strings.TrimSpace(home), strings.TrimSpace(specDir)))
}

// VerifyShimSpecDirLink validates that <home>/<specDir> is already exposed for
// the shim without modifying <home>. Cubestor shared snapshot directories are
// published with the link already in place; read/restore paths must never write
// into them because doing so races concurrent cleanup on another node.
func VerifyShimSpecDirLink(home, specDir string) error {
	ok, err := inspectShimSpecDirLink(home, specDir)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("shim spec path %s does not exist", filepath.Join(strings.TrimSpace(home), strings.TrimSpace(specDir)))
	}
	return nil
}

func inspectShimSpecDirLink(home, specDir string) (bool, error) {
	home = strings.TrimSpace(home)
	specDir = strings.TrimSpace(specDir)
	if home == "" || specDir == "" || specDir == SnapshotMetadataDir {
		return true, nil
	}
	if strings.ContainsAny(specDir, `/\`) || strings.Contains(specDir, "..") {
		return false, fmt.Errorf("invalid shim spec dir %q", specDir)
	}
	meta := filepath.Join(home, SnapshotMetadataDir)
	if _, err := os.Stat(meta); err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	link := filepath.Join(home, specDir)
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(link)
			if err == nil && (target == SnapshotMetadataDir || filepath.Clean(target) == meta) {
				return true, nil
			}
		} else if info.IsDir() {
			if _, err := os.Stat(filepath.Join(link, "metadata.json")); err == nil {
				return true, nil
			}
		}
		return false, fmt.Errorf("shim spec path %s already exists", link)
	} else if !os.IsNotExist(err) {
		return false, err
	}
	return false, nil
}

// IsSharedSnapshotPath reports whether path lies inside the Cubestor cross-node
// shared snapshot metadata root. Read/recovery/restore paths must not create or
// repair files inside the shared directory.
func IsSharedSnapshotPath(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	clean := filepath.Clean(path)
	return isPathWithinRoot(clean, CubestorSharedRoot())
}

func isPathWithinRoot(path, root string) bool {
	root = strings.TrimSpace(root)
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// isStrictSubpathOf reports whether path lies strictly beneath root (never
// equal to root).
func isStrictSubpathOf(path, root string) bool {
	return isPathWithinRoot(path, root) && filepath.Clean(path) != filepath.Clean(strings.TrimSpace(root))
}
