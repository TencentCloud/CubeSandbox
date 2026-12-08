// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// virtio-pmem requires the backing file size to be a multiple of 2 MiB.
const pmemAlignmentBytes = int64(2 * 1024 * 1024)

func createExt4Image(ctx context.Context, rootfsDir, ext4Path string) error {
	sizeBytes, fileCount, err := directorySizeAndFileCount(rootfsDir)
	if err != nil {
		return err
	}

	const mib = int64(1024 * 1024)

	// Fixed overhead (default 256 MiB, configurable).
	fixedOverhead := ext4FixedOverheadMiB() * mib

	// Percentage overhead: configurable percentage of the data size (default 10%).
	percentageOverhead := sizeBytes * ext4OverheadPercent() / 100

	// Per-file overhead: ~1 KiB per file for inode (256 B) + directory entry + indirect block alignment.
	perFileOverhead := fileCount * 1024

	raw := sizeBytes + fixedOverhead + percentageOverhead + perFileOverhead

	// Preserve scratch headroom for mkfs.ext4's default inode table. The final
	// artifact size is determined by resize2fs, not this initial allocation.
	if raw < 1024*mib {
		raw = 1024 * mib
	}

	// Align up to 256 MiB boundary for initial sparse allocation before mkfs.
	alignment := int64(256) * mib
	imageSize := ((raw + alignment - 1) / alignment) * alignment

	if err := runCommand(ctx, "", "truncate", "-s", strconv.FormatInt(imageSize, 10), ext4Path); err != nil {
		return fmt.Errorf("truncate ext4 image failed: %w", err)
	}
	// The published rootfs is a read-only overlay lower layer; a journal would
	// consume space that resize2fs -M cannot reclaim.
	if err := runCommand(ctx, "", "mkfs.ext4", "-F", "-b", "4096", "-O", "^has_journal", "-d", rootfsDir, ext4Path); err != nil {
		return fmt.Errorf("mkfs.ext4 failed: %w", err)
	}

	return shrinkAndAlign(ctx, ext4Path)
}

// shrinkAndAlign finalizes an unmounted ext4 image for virtio-pmem. Both build
// paths use the same repair, shrink, alignment, and read-only verification steps.
func shrinkAndAlign(ctx context.Context, ext4Path string) error {
	if err := runE2fsck(ctx, ext4Path); err != nil {
		return fmt.Errorf("pre-shrink e2fsck failed: %w", err)
	}
	if err := runCommand(ctx, "", "resize2fs", "-M", ext4Path); err != nil {
		return fmt.Errorf("resize2fs shrink failed: %w", err)
	}
	fi, err := os.Stat(ext4Path)
	if err != nil {
		return fmt.Errorf("stat shrunk ext4 image failed: %w", err)
	}
	fsSize := fi.Size()
	if fsSize <= 0 {
		return fmt.Errorf("shrunk ext4 image %s is empty", ext4Path)
	}
	// Use apparent length, not allocated blocks, and round up so no filesystem
	// data is truncated. virtio-pmem requires a multiple of 2 MiB.
	alignedSize := alignUp(fsSize, pmemAlignmentBytes)
	if alignedSize != fsSize {
		if err := runCommand(ctx, "", "truncate", "-s", strconv.FormatInt(alignedSize, 10), ext4Path); err != nil {
			return fmt.Errorf("truncate ext4 image to pmem-aligned size %d failed: %w", alignedSize, err)
		}
	}
	if err := verifyExt4Image(ctx, ext4Path); err != nil {
		return fmt.Errorf("post-truncate e2fsck failed: %w", err)
	}
	return nil
}

func verifyExt4Image(ctx context.Context, ext4Path string) error {
	// Reject any inconsistency after shrink without modifying the artifact.
	return runCommand(ctx, "", "e2fsck", "-fn", ext4Path)
}

func runE2fsck(ctx context.Context, ext4Path string) error {
	cmd := exec.CommandContext(ctx, "e2fsck", "-fy", ext4Path)
	output, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// e2fsck exit codes:
		// 0: no errors
		// 1: file system errors corrected
		// 2: file system errors corrected, system should be rebooted
		// >= 4: uncorrected or operational errors
		if exitErr.ExitCode() == 1 || exitErr.ExitCode() == 2 {
			log.G(ctx).Warnf("e2fsck repaired ext4 image %s (exit %d): %s", ext4Path, exitErr.ExitCode(), strings.TrimSpace(string(output)))
			return nil
		}
	}
	return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
}

// EnsureArtifactBuildPreflight asserts that the host has all necessary tools
// installed to build images before starting a long-running workflow.
func EnsureArtifactBuildPreflight(ctx context.Context) error {
	requiredCommands := []string{"mkfs.ext4", "truncate", "resize2fs", "e2fsck"}
	if !nativeRootfsExportEnabled() {
		if hasDockerlessRootfsExportTools() {
			requiredCommands = append(requiredCommands, "skopeo", "umoci")
		} else {
			requiredCommands = append(requiredCommands, "docker", "tar")
		}
	}
	if loopMountExt4Enabled() {
		requiredCommands = append(requiredCommands, "losetup", "mount", "umount")
	}

	for _, cmd := range requiredCommands {
		if _, err := executableLookPath(cmd); err != nil {
			return fmt.Errorf("required command %q is not available: %w", cmd, err)
		}
	}
	return checkMkfsExt4DSupport(ctx)
}

func checkMkfsExt4DSupport(ctx context.Context) error {
	output, err := exec.CommandContext(ctx, "mkfs.ext4", "-h").CombinedOutput()
	helpText := string(output)
	if err != nil && helpText == "" {
		return fmt.Errorf("failed to probe mkfs.ext4 help output: %w", err)
	}
	if !strings.Contains(helpText, "-d") {
		return fmt.Errorf("mkfs.ext4 on cubemaster node does not appear to support the -d option required for rootfs image creation")
	}
	return nil
}

// publishExt4 atomically makes the built ext4 visible at dstPath.
// When built in local workDir (srcPath != tmpDstPath), it hashes locally first
// (avoiding a network read-back) and streams the single file into tmpDstPath
// before renaming into place.
func publishExt4(srcPath, tmpDstPath, dstPath string, skipSHA256 bool) (BuildResult, error) {
	if srcPath == tmpDstPath {
		if err := os.Rename(tmpDstPath, dstPath); err != nil { // NOCC:Path Traversal()
			_ = os.Remove(tmpDstPath)
			return BuildResult{}, fmt.Errorf("publish ext4 artifact failed: %w", err)
		}
		return newBuildResult(dstPath, skipSHA256)
	}

	result, err := newBuildResult(srcPath, skipSHA256)
	if err != nil {
		return BuildResult{}, err
	}
	if err := copyFile(srcPath, tmpDstPath); err != nil {
		_ = os.Remove(tmpDstPath)
		return BuildResult{}, fmt.Errorf("copy ext4 artifact to store failed: %w", err)
	}
	if err := os.Rename(tmpDstPath, dstPath); err != nil { // NOCC:Path Traversal()
		_ = os.Remove(tmpDstPath)
		return BuildResult{}, fmt.Errorf("publish ext4 artifact failed: %w", err)
	}
	result.Ext4Path = dstPath
	return result, nil
}

func copyFile(srcPath, dstPath string) error {
	src, err := os.Open(srcPath) // NOCC:Path Traversal()
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.Create(dstPath) // NOCC:Path Traversal()
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(dst, src, make([]byte, 4*1024*1024))
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func BuildExt4(ctx context.Context, source *PreparedSource, opts BuildOptions) (BuildResult, error) {
	workDir := filepath.Join(ArtifactWorkRootDir(), opts.ArtifactID)
	storeDir, err := ResolveArtifactStoreDir(ctx, opts.ArtifactID)
	if err != nil {
		return BuildResult{}, err
	}
	localFastStore := isLocalFastFS(storeDir)
	storeRootfsDir := filepath.Join(storeDir, "rootfs")
	ext4Path := filepath.Join(storeDir, opts.ArtifactID+".ext4")
	// Build into a temp sibling and atomically rename into place. The artifact
	// is only ever visible under its final name once it is COMPLETE: a crash
	// mid-mkfs leaves a full-size sparse file whose stat and even sha256 look
	// plausible, and the in-progress marker expires after 2h, so neither can
	// prove completion. The build marker now only guards against concurrent
	// cleanup; existence of the final name is what reuse trusts.
	tmpExt4Path := ext4Path + ".tmp." + strconv.Itoa(os.Getpid())
	// When storeDir is on a slow/shared filesystem (e.g. NFS/CFS), keep all
	// intermediate build files in local workDir and publish only the final ext4.
	buildExt4Path := tmpExt4Path
	if !localFastStore {
		buildExt4Path = filepath.Join(workDir, opts.ArtifactID+".ext4")
	}
	keepStoreDir := false

	// Publish the in-progress marker before anything is written under storeDir.
	// The native exporter keeps its layer prefetch dir inside storeDir, so a
	// cleanup running in ANOTHER process (CubeTemplateCenter builds while
	// CubeMaster cleans up) would otherwise be free to RemoveAll the directory
	// from under this build.
	releaseMarker, err := MarkArtifactBuildInProgress(storeDir)
	if err != nil {
		// Best-effort: losing the guard is preferable to failing the build.
		log.G(ctx).Warnf("cannot mark artifact build in progress for %s: %v", storeDir, err)
	}
	defer releaseMarker()

	// Phase 2: loop-mount streaming build (optional, auto-detects capability).
	// Passes PostRootfsExport down to be executed before unmounting the loop device.
	// Streaming Phase 2 is currently only implemented for docker and native modes.
	if loopMountExt4Enabled() && canUseLoopMount() && (source.ExportMode == ExportModeDocker || source.ExportMode == ExportModeNative) {
		estimatedPhase2, err := estimateImageSizeFromInspect(ctx, source)
		if err != nil {
			log.G(ctx).Warnf("cannot estimate image size for Phase 2, falling back to Phase 1: %v", err)
		} else {
			if err := checkDiskSpace(ctx, storeDir, estimatedPhase2); err != nil {
				return BuildResult{}, err
			}
			streamCtx, streamSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImageStreamExt4,
				trace.WithAttributes(
					attribute.String(telemetry.AttrArtifactID, opts.ArtifactID),
					attribute.String(telemetry.AttrExportMode, source.ExportMode.Name()),
				))
			streamErr := createExt4ImageStreaming(streamCtx, source, workDir, buildExt4Path, estimatedPhase2, opts.PostRootfsExport)
			if streamErr != nil {
				telemetry.End(streamSpan, streamErr)
				if errors.Is(streamErr, ErrPostExportPermanent) {
					_ = os.RemoveAll(workDir)
					_ = os.Remove(tmpExt4Path)
					return BuildResult{}, streamErr
				}
				log.G(ctx).Warnf("loop-mount streaming ext4 build failed, falling back to phase-1: %v", streamErr)
				_ = os.RemoveAll(workDir)
				_ = os.Remove(tmpExt4Path)
			} else {
				result, err := publishExt4(buildExt4Path, tmpExt4Path, ext4Path, opts.SkipSHA256)
				if err != nil {
					telemetry.End(streamSpan, err)
					_ = os.RemoveAll(workDir)
					_ = os.Remove(tmpExt4Path)
					return BuildResult{}, err
				}
				telemetry.End(streamSpan, nil)
				_ = os.RemoveAll(workDir)
				keepStoreDir = true
				return result, nil
			}
		}
	}

	estimatedSizeBytes, err := estimateImageSizeFromInspect(ctx, source)
	if err != nil {
		log.G(ctx).Warnf("cannot estimate image size for disk-space check, skipping: %v", err)
	} else if estimatedSizeBytes > 0 {
		if err := checkDiskSpace(ctx, storeDir, estimatedSizeBytes); err != nil {
			return BuildResult{}, err
		}
	}

	defer func() {
		if workDir != "" {
			if err := os.RemoveAll(workDir); err != nil {
				log.G(ctx).Warnf("cleanup workDir %s failed: %v", workDir, err)
			}
		}
		if !keepStoreDir {
			if storeDir != "" {
				if err := os.RemoveAll(storeDir); err != nil {
					log.G(ctx).Warnf("cleanup storeDir %s failed: %v", storeDir, err)
				}
			}
		} else if localFastStore && storeRootfsDir != "" {
			if err := os.RemoveAll(storeRootfsDir); err != nil {
				log.G(ctx).Warnf("cleanup storeRootfsDir %s failed: %v", storeRootfsDir, err)
			}
		}
	}()

	rootfsCtx, rootfsSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImageRootfs,
		trace.WithAttributes(
			attribute.String(telemetry.AttrExportMode, source.ExportMode.Name()),
			attribute.Bool(telemetry.AttrPullDeferred, source.ExportMode != ExportModeDocker),
		))
	rootfsDir := storeRootfsDir
	if !localFastStore {
		rootfsDir = filepath.Join(workDir, "rootfs")
		if err := os.MkdirAll(rootfsDir, 0o755); err != nil {
			telemetry.End(rootfsSpan, err)
			return BuildResult{}, err
		}
	}
	if err := exportImageRootfs(rootfsCtx, source, rootfsDir); err != nil {
		telemetry.End(rootfsSpan, err)
		return BuildResult{}, err
	}
	if opts.PostRootfsExport != nil {
		if err := opts.PostRootfsExport(rootfsCtx, rootfsDir); err != nil {
			telemetry.End(rootfsSpan, err)
			return BuildResult{}, err
		}
	}
	telemetry.End(rootfsSpan, nil)

	ext4Ctx, ext4Span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImageExt4,
		trace.WithAttributes(
			attribute.String(telemetry.AttrArtifactID, opts.ArtifactID),
			attribute.String(telemetry.AttrExportMode, source.ExportMode.Name()),
		))
	if err := createExt4Image(ext4Ctx, rootfsDir, buildExt4Path); err != nil {
		telemetry.End(ext4Span, err)
		_ = os.Remove(buildExt4Path)
		return BuildResult{}, err
	}
	result, err := publishExt4(buildExt4Path, tmpExt4Path, ext4Path, opts.SkipSHA256)
	if err != nil {
		telemetry.End(ext4Span, err)
		return BuildResult{}, err
	}
	telemetry.End(ext4Span, nil)
	keepStoreDir = true
	return result, nil
}

func newBuildResult(ext4Path string, skipSHA256 bool) (BuildResult, error) {
	if skipSHA256 {
		fi, err := os.Stat(ext4Path)
		if err != nil {
			return BuildResult{}, err
		}
		return BuildResult{Ext4Path: ext4Path, SizeBytes: fi.Size()}, nil
	}
	shaValue, sizeBytes, err := computeFileSHA256(ext4Path)
	if err != nil {
		return BuildResult{}, err
	}
	return BuildResult{Ext4Path: ext4Path, SHA256: shaValue, SizeBytes: sizeBytes}, nil
}
