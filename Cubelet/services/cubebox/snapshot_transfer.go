// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// snapshotTransferChunkBytes stays safely below gRPC's default 4MiB
	// message limit while amortizing framing overhead for large sparse files.
	snapshotTransferChunkBytes        = 1 << 20 // 1 MiB
	snapshotCatalogBaseName           = "catalog.json"
	maxSnapshotMetaFileBytes   uint64 = 64 << 20 // 64 MiB
)

// snapshotPackageManifest is carried as JSON inside the opening
// SNAPSHOT_PACKAGE_CHUNK_MANIFEST frame.
type snapshotPackageManifest struct {
	TemplateID        string            `json:"template_id"`
	InstanceType      string            `json:"instance_type,omitempty"`
	SpecDir           string            `json:"spec_dir"`
	Backend           string            `json:"backend"`
	Kind              string            `json:"kind,omitempty"`
	RootfsSizeBytes   uint64            `json:"rootfs_size_bytes"`
	MemorySizeBytes   uint64            `json:"memory_size_bytes,omitempty"`
	ComponentVersions map[string]string `json:"component_versions,omitempty"`
	EnvdInitHash      string            `json:"envd_init_hash,omitempty"`
}

func (s *service) ExportSnapshotPackage(req *cubebox.ExportSnapshotPackageRequest, stream cubebox.CubeboxMgr_ExportSnapshotPackageServer) error {
	ctx := stream.Context()
	templateID := strings.TrimSpace(req.GetTemplateID())
	if templateID == "" {
		return status.Error(codes.InvalidArgument, "templateID is required")
	}
	if err := pathutil.ValidateSafeID(templateID); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid templateID: %v", err)
	}
	if !storage.IsCowBackend() {
		return status.Error(codes.FailedPrecondition, "ExportSnapshotPackage requires storage_backend=cubecow")
	}
	backend, err := resolveRequestStorageBackend(req.GetBackend())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid backend: %v", err)
	}
	if backend != cow.BackendXFS {
		return status.Errorf(codes.FailedPrecondition, "ExportSnapshotPackage only supports local xfs backend, got %q", backend)
	}

	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"step":       "exportSnapshotPackage",
		"templateID": templateID,
		"backend":    backend,
	})

	entry, err := storage.GetLocalSnapshotFor(ctx, backend, templateID)
	if err != nil || entry == nil {
		return status.Errorf(codes.NotFound, "local snapshot %s not found: %v", templateID, err)
	}
	if strings.TrimSpace(entry.RootfsVol) == "" || strings.TrimSpace(entry.MetaDir) == "" || strings.TrimSpace(entry.SpecDir) == "" {
		return status.Errorf(codes.FailedPrecondition, "snapshot %s catalog missing required fields", templateID)
	}

	resolveObjectSize := func(vol, kind, defaultKind string) (string, uint64, error) {
		if strings.TrimSpace(kind) == "" {
			kind = defaultKind
		}
		p, rErr := storage.ResolveObjectPathFor(ctx, backend, vol, kind)
		if rErr != nil {
			return "", 0, rErr
		}
		st, sErr := os.Stat(p)
		if sErr != nil {
			return "", 0, sErr
		}
		if st.Size() < 0 {
			return p, 0, nil
		}
		return p, uint64(st.Size()), nil
	}

	rootfsPath, rootfsSize, err := resolveObjectSize(entry.RootfsVol, entry.RootfsKind, storage.CowKindSnapshot)
	if err != nil {
		return status.Errorf(codes.Internal, "resolve rootfs %s: %v", entry.RootfsVol, err)
	}
	if rootfsSize == 0 {
		return status.Errorf(codes.FailedPrecondition, "snapshot %s rootfs %s is empty", templateID, entry.RootfsVol)
	}

	var memoryPath string
	var memorySize uint64
	if strings.TrimSpace(entry.MemoryVol) != "" {
		memoryPath, memorySize, err = resolveObjectSize(entry.MemoryVol, entry.MemoryKind, storage.CowKindVolume)
		if err != nil {
			return status.Errorf(codes.Internal, "resolve memory %s: %v", entry.MemoryVol, err)
		}
	}

	manifest := snapshotPackageManifest{
		TemplateID:        templateID,
		InstanceType:      entry.InstanceType,
		SpecDir:           entry.SpecDir,
		Backend:           backend,
		Kind:              entry.Kind,
		RootfsSizeBytes:   rootfsSize,
		MemorySizeBytes:   memorySize,
		ComponentVersions: cloneStringMap(entry.ComponentVersions),
		EnvdInitHash:      entry.EnvdInitHash,
	}
	manifestBytes, err := json.Marshal(&manifest)
	if err != nil {
		return status.Errorf(codes.Internal, "marshal snapshot manifest: %v", err)
	}
	if err := stream.Send(&cubebox.SnapshotPackageChunk{
		Kind:      cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_MANIFEST,
		RequestID: req.GetRequestID(),
		Data:      manifestBytes,
		Eof:       true,
	}); err != nil {
		return wrapExportStreamErr(err, "send snapshot manifest")
	}

	if err := streamMetaDirFiles(ctx, entry.MetaDir, func(relPath string, offset uint64, data []byte, eof bool) error {
		return stream.Send(&cubebox.SnapshotPackageChunk{
			Kind:   cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_META_FILE,
			Path:   relPath,
			Offset: offset,
			Data:   data,
			Eof:    eof,
		})
	}); err != nil {
		return wrapExportStreamErr(err, "stream metadata files")
	}

	sendSparse := func(kind cubebox.SnapshotPackageChunkKind, filePath string) (uint64, error) {
		sent, sErr := streamSparseFile(ctx, filePath, func(offset uint64, data []byte) error {
			return stream.Send(&cubebox.SnapshotPackageChunk{
				Kind:   kind,
				Offset: offset,
				Data:   data,
			})
		})
		if sErr != nil {
			return sent, sErr
		}
		return sent, stream.Send(&cubebox.SnapshotPackageChunk{Kind: kind, Eof: true})
	}

	rootfsSent, err := sendSparse(cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_ROOTFS, rootfsPath)
	if err != nil {
		return wrapExportStreamErr(err, "stream rootfs %s", entry.RootfsVol)
	}
	var memorySent uint64
	if memoryPath != "" && memorySize > 0 {
		memorySent, err = sendSparse(cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_MEMORY, memoryPath)
		if err != nil {
			return wrapExportStreamErr(err, "stream memory %s", entry.MemoryVol)
		}
	}

	stepLog.Infof("ExportSnapshotPackage finished: rootfs_logical=%d rootfs_sent=%d memory_logical=%d memory_sent=%d",
		manifest.RootfsSizeBytes, rootfsSent, manifest.MemorySizeBytes, memorySent)
	return nil
}

func (s *service) ImportSnapshotPackage(stream cubebox.CubeboxMgr_ImportSnapshotPackageServer) error {
	ctx := stream.Context()
	rsp := &cubebox.ImportSnapshotPackageResponse{
		Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}

	var (
		backend            string
		layout             snapshotWorkLayout
		stepLog            *log.CubeWrapperLogEntry
		rootfsObj          *storage.CowSnapshotObject
		memoryObj          *storage.CowSnapshotObject
		rootfsFile         *os.File
		memoryFile         *os.File
		workPrepared       bool
		published          bool
		metaFiles          = make(map[string]*os.File)
		completedMetaFiles = make(map[string]struct{})
		receivedMetaFiles  = 0
		rootfsEOF          = false
		memoryEOF          = false
	)

	closeOpenFiles := func() {
		for _, f := range metaFiles {
			_ = f.Close()
		}
		metaFiles = make(map[string]*os.File)
		if rootfsFile != nil {
			_ = rootfsFile.Close()
			rootfsFile = nil
		}
		if memoryFile != nil {
			_ = memoryFile.Close()
			memoryFile = nil
		}
	}
	cleanupOnErr := func() {
		closeOpenFiles()
		if workPrepared {
			layout.discardTmpDir()
		}
		if published {
			_ = os.RemoveAll(layout.Home) // NOCC:Path Traversal()
		}
		if memoryObj != nil || rootfsObj != nil {
			cleanupCtx, cancel := detachedSnapshotWorkContext(ctx)
			defer cancel()
			cleanupCowSnapshotObjectsOn(cleanupCtx, stepLog, backend, memoryObj, rootfsObj)
		}
	}
	fail := func(code errorcode.ErrorCode, format string, args ...any) error {
		cleanupOnErr()
		rsp.Ret.RetCode = code
		rsp.Ret.RetMsg = fmt.Sprintf(format, args...)
		return stream.SendAndClose(rsp)
	}

	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return fail(errorcode.ErrorCode_InvalidParamFormat, "empty snapshot package stream")
		}
		return err
	}
	rsp.RequestID = first.GetRequestID()
	if first.GetKind() != cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_MANIFEST {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "first chunk must be SNAPSHOT_PACKAGE_CHUNK_MANIFEST")
	}

	var manifest snapshotPackageManifest
	if err := json.Unmarshal(first.GetData(), &manifest); err != nil {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "decode snapshot manifest: %v", err)
	}
	templateID := strings.TrimSpace(manifest.TemplateID)
	rsp.TemplateID = templateID
	if templateID == "" {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "manifest template_id is required")
	}
	if err := pathutil.ValidateSafeID(templateID); err != nil {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "invalid template_id: %v", err)
	}
	specDir := strings.TrimSpace(manifest.SpecDir)
	if specDir == "" || strings.ContainsAny(specDir, `/\`) || specDir == "." || specDir == ".." {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "invalid manifest spec_dir: %q", manifest.SpecDir)
	}
	if manifest.RootfsSizeBytes == 0 || manifest.RootfsSizeBytes > math.MaxInt64 || manifest.MemorySizeBytes > math.MaxInt64 {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "manifest volume sizes are invalid")
	}
	if !storage.IsCowBackend() {
		return fail(errorcode.ErrorCode_PreConditionFailed, "ImportSnapshotPackage requires storage_backend=cubecow")
	}
	backend, err = resolveRequestStorageBackend(manifest.Backend)
	if err != nil {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "%v", err)
	}
	if backend != cow.BackendXFS {
		return fail(errorcode.ErrorCode_PreConditionFailed, "ImportSnapshotPackage only supports local xfs backend, got %q", backend)
	}

	stepLog = log.G(ctx).WithFields(CubeLog.Fields{
		"step":       "importSnapshotPackage",
		"templateID": templateID,
		"backend":    backend,
	})
	layout, err = prepareSnapshotWorkLayout(backend, storage.SnapshotKindNormal, templateID, "", specDir)
	if err != nil {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "prepare snapshot layout: %v", err)
	}

	createAndOpenVolume := func(createFn func(context.Context, string, string, uint64) (*storage.CowSnapshotObject, error), size uint64, label string) (*storage.CowSnapshotObject, *os.File, errorcode.ErrorCode, error) {
		obj, cErr := createFn(ctx, backend, templateID, size)
		if cErr != nil {
			code := errorcode.ErrorCode_Unknown
			if errors.Is(cErr, storage.ErrCowObjectAlreadyExists) {
				code = errorcode.ErrorCode_PreConditionFailed
			}
			return nil, nil, code, fmt.Errorf("create imported %s volume: %w", label, cErr)
		}
		f, oErr := os.OpenFile(obj.DevPath, os.O_RDWR, 0600)
		if oErr != nil {
			return obj, nil, errorcode.ErrorCode_Unknown, fmt.Errorf("open imported %s file: %w", label, oErr)
		}
		return obj, f, errorcode.ErrorCode_Success, nil
	}

	// Reserve the canonical CoW volumes before touching the staging directory so
	// a concurrent import for the same templateID fails with AlreadyExists rather
	// than deleting an in-flight peer's TmpHome.
	var errCode errorcode.ErrorCode
	rootfsObj, rootfsFile, errCode, err = createAndOpenVolume(storage.CreateImportedTemplateRootfsFor, manifest.RootfsSizeBytes, "rootfs")
	if err != nil {
		return fail(errCode, "%v", err)
	}
	hasMemory := manifest.MemorySizeBytes > 0
	if hasMemory {
		memoryObj, memoryFile, errCode, err = createAndOpenVolume(storage.CreateMemoryVolumeFor, manifest.MemorySizeBytes, "memory")
		if err != nil {
			return fail(errCode, "%v", err)
		}
	}

	layout.discardTmpDir()
	workPrepared = true
	if err := layout.prepareWork(ctx); err != nil {
		return fail(errorcode.ErrorCode_Unknown, "prepare snapshot work dir: %v", err)
	}

	writeSparseChunk := func(dst *os.File, chunk *cubebox.SnapshotPackageChunk, limit uint64, label string) (bool, errorcode.ErrorCode, error) {
		if data := chunk.GetData(); len(data) > 0 {
			if err := validateChunkRange(chunk.GetOffset(), len(data), limit); err != nil {
				return false, errorcode.ErrorCode_InvalidParamFormat, fmt.Errorf("%s chunk out of bounds: %w", label, err)
			}
			if _, wErr := dst.WriteAt(data, int64(chunk.GetOffset())); wErr != nil {
				return false, errorcode.ErrorCode_Unknown, fmt.Errorf("write %s at offset %d: %w", label, chunk.GetOffset(), wErr)
			}
		}
		return chunk.GetEof(), errorcode.ErrorCode_Success, nil
	}

	for {
		chunk, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			cleanupOnErr()
			return recvErr
		}

		switch chunk.GetKind() {
		case cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_META_FILE:
			relPath, pathErr := sanitizeRelativeMetaPath(chunk.GetPath())
			if pathErr != nil {
				return fail(errorcode.ErrorCode_InvalidParamFormat, "%v", pathErr)
			}
			if _, done := completedMetaFiles[relPath]; done {
				return fail(errorcode.ErrorCode_InvalidParamFormat, "duplicate chunk for completed meta file %s", relPath)
			}
			data := chunk.GetData()
			if err := validateChunkRange(chunk.GetOffset(), len(data), maxSnapshotMetaFileBytes); err != nil {
				return fail(errorcode.ErrorCode_InvalidParamFormat, "meta file %s chunk out of bounds: %v", relPath, err)
			}
			f, ok := metaFiles[relPath]
			if !ok {
				targetPath := filepath.Join(layout.MetaWork, filepath.FromSlash(relPath))
				if _, underErr := pathutil.ValidatePathUnderBase(layout.MetaWork, targetPath); underErr != nil {
					return fail(errorcode.ErrorCode_InvalidParamFormat, "meta path outside work dir: %v", underErr)
				}
				if mkErr := os.MkdirAll(filepath.Dir(targetPath), 0755); mkErr != nil {
					return fail(errorcode.ErrorCode_Unknown, "create meta dir for %s: %v", relPath, mkErr)
				}
				f, err = os.OpenFile(targetPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
				if err != nil {
					return fail(errorcode.ErrorCode_Unknown, "create meta file %s: %v", relPath, err)
				}
				metaFiles[relPath] = f
				receivedMetaFiles++
			}
			if len(data) > 0 {
				if _, wErr := f.WriteAt(data, int64(chunk.GetOffset())); wErr != nil {
					return fail(errorcode.ErrorCode_Unknown, "write meta file %s: %v", relPath, wErr)
				}
			}
			if chunk.GetEof() {
				syncErr := f.Sync()
				closeErr := f.Close()
				delete(metaFiles, relPath)
				if syncErr != nil {
					return fail(errorcode.ErrorCode_Unknown, "sync meta file %s: %v", relPath, syncErr)
				}
				if closeErr != nil {
					return fail(errorcode.ErrorCode_Unknown, "close meta file %s: %v", relPath, closeErr)
				}
				completedMetaFiles[relPath] = struct{}{}
			}

		case cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_ROOTFS:
			eof, code, wErr := writeSparseChunk(rootfsFile, chunk, manifest.RootfsSizeBytes, "rootfs")
			if wErr != nil {
				return fail(code, "%v", wErr)
			}
			if eof {
				rootfsEOF = true
			}

		case cubebox.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_MEMORY:
			if !hasMemory || memoryFile == nil {
				return fail(errorcode.ErrorCode_InvalidParamFormat, "received memory chunk for snapshot without memory in manifest")
			}
			eof, code, wErr := writeSparseChunk(memoryFile, chunk, manifest.MemorySizeBytes, "memory")
			if wErr != nil {
				return fail(code, "%v", wErr)
			}
			if eof {
				memoryEOF = true
			}

		default:
			return fail(errorcode.ErrorCode_InvalidParamFormat, "unexpected chunk kind %v", chunk.GetKind())
		}
	}

	if receivedMetaFiles == 0 {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "snapshot package stream contained no metadata files")
	}
	if len(metaFiles) > 0 {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "snapshot package stream ended with %d incomplete metadata file(s)", len(metaFiles))
	}
	if !rootfsEOF {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "snapshot package stream missing rootfs EOF marker")
	}
	if hasMemory && !memoryEOF {
		return fail(errorcode.ErrorCode_InvalidParamFormat, "snapshot package stream missing memory EOF marker")
	}

	if err := rootfsFile.Sync(); err != nil {
		return fail(errorcode.ErrorCode_Unknown, "sync imported rootfs: %v", err)
	}
	if memoryFile != nil {
		if err := memoryFile.Sync(); err != nil {
			return fail(errorcode.ErrorCode_Unknown, "sync imported memory: %v", err)
		}
	}
	closeOpenFiles()

	if err := deactivateCowSnapshotObjectsOn(ctx, stepLog, backend, memoryObj, rootfsObj); err != nil {
		return fail(errorcode.ErrorCode_Unknown, "deactivate imported snapshot objects: %v", err)
	}
	if err := layout.publish(); err != nil {
		return fail(errorcode.ErrorCode_Unknown, "publish imported snapshot dir: %v", err)
	}
	published = true
	if err := storage.EnsureShimSpecDirLink(layout.Home, specDir); err != nil {
		return fail(errorcode.ErrorCode_Unknown, "create shim spec dir symlink: %v", err)
	}

	instanceType := strings.TrimSpace(manifest.InstanceType)
	if instanceType == "" {
		instanceType = "cubebox"
	}
	kind := strings.TrimSpace(manifest.Kind)
	if kind == "" {
		kind = storage.CatalogKindRuntimeSnapshot
	}
	var memoryVol, memoryKind string
	if memoryObj != nil {
		memoryVol, memoryKind = memoryObj.Name, memoryObj.Kind
	}
	catalogEntry := &storage.SnapshotCatalogEntry{
		SnapshotID:        templateID,
		InstanceType:      instanceType,
		SpecDir:           specDir,
		SnapshotPath:      layout.Home,
		MetaDir:           layout.MetaDir,
		RootfsVol:         rootfsObj.Name,
		RootfsKind:        rootfsObj.Kind,
		MemoryVol:         memoryVol,
		MemoryKind:        memoryKind,
		RootfsSizeBytes:   manifest.RootfsSizeBytes,
		ComponentVersions: cloneStringMap(manifest.ComponentVersions),
		Kind:              kind,
		EnvdInitHash:      manifest.EnvdInitHash,
		Backend:           backend,
	}
	if err := storage.WriteSnapshotCatalogFor(backend, catalogEntry); err != nil {
		return fail(errorcode.ErrorCode_Unknown, "write imported snapshot catalog: %v", err)
	}

	versions := guestEnvironmentVersionsFromComponentMap(manifest.ComponentVersions, guestEnvironmentVersions{})
	rsp.SnapshotPath = layout.Home
	rsp.RootfsVol = rootfsObj.Name
	rsp.MemoryVol = memoryVol
	rsp.GuestImageVersion = versions.GuestImage
	rsp.AgentVersion = versions.Agent
	rsp.KernelVersion = versions.Kernel
	rsp.ShimVersion = versions.Shim
	rsp.RootfsSizeBytes = manifest.RootfsSizeBytes

	stepLog.Infof("ImportSnapshotPackage completed successfully: snapshotPath=%s rootfs=%s memory=%s",
		layout.Home, rootfsObj.Name, memoryVol)
	return stream.SendAndClose(rsp)
}

// validateChunkRange verifies offset + dataLen <= limit without uint64 overflow
// and ensures offset fits in a non-negative int64 for os.File.WriteAt.
func validateChunkRange(offset uint64, dataLen int, limit uint64) error {
	if dataLen < 0 {
		return errors.New("negative chunk length")
	}
	if offset > math.MaxInt64 || offset > limit {
		return fmt.Errorf("offset %d exceeds limit %d", offset, limit)
	}
	if uint64(dataLen) > limit-offset {
		return fmt.Errorf("offset %d + len %d exceeds limit %d", offset, dataLen, limit)
	}
	return nil
}

func sanitizeRelativeMetaPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("invalid metadata file path %q", raw)
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") || filepath.Base(cleaned) == snapshotCatalogBaseName {
		return "", fmt.Errorf("unsafe metadata file path %q", raw)
	}
	return cleaned, nil
}

func streamMetaDirFiles(ctx context.Context, metaDir string, emit func(relPath string, offset uint64, data []byte, eof bool) error) error {
	var files []string
	if err := filepath.WalkDir(metaDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink inside snapshot metadata: %s", path)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, relErr := filepath.Rel(metaDir, path)
		if relErr != nil {
			return relErr
		}
		if relSlash := filepath.ToSlash(rel); filepath.Base(relSlash) != snapshotCatalogBaseName {
			files = append(files, relSlash)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Strings(files)

	buf := make([]byte, snapshotTransferChunkBytes)
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := os.Open(filepath.Join(metaDir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		var offset uint64
		for {
			n, readErr := f.Read(buf)
			eof := errors.Is(readErr, io.EOF)
			if readErr != nil && !eof {
				_ = f.Close()
				return readErr
			}
			if n > 0 || eof {
				var payload []byte
				if n > 0 {
					payload = append([]byte(nil), buf[:n]...)
				}
				if err := emit(rel, offset, payload, eof); err != nil {
					_ = f.Close()
					return err
				}
				offset += uint64(n)
			}
			if eof {
				break
			}
		}
		_ = f.Close()
	}
	return nil
}

// streamSparseFile scans a regular file with Linux SEEK_DATA/SEEK_HOLE (with
// graceful fallback to full scan) and emits only non-zero chunks.
func streamSparseFile(ctx context.Context, path string, emit func(offset uint64, data []byte) error) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil || st.Size() <= 0 {
		return 0, err
	}
	fileSize := st.Size()
	buf := make([]byte, snapshotTransferChunkBytes)
	fd := int(f.Fd())
	var pos int64
	var totalSent uint64
	seekSupported := true

	for pos < fileSize {
		if err := ctx.Err(); err != nil {
			return totalSent, err
		}
		dataStart, dataEnd := pos, fileSize
		if seekSupported {
			nextData, sErr := unix.Seek(fd, pos, unix.SEEK_DATA)
			if sErr != nil {
				if errors.Is(sErr, syscall.ENXIO) {
					break
				}
				if errors.Is(sErr, syscall.EINVAL) || errors.Is(sErr, syscall.EOPNOTSUPP) || errors.Is(sErr, syscall.ENOTTY) {
					seekSupported = false
				} else {
					return totalSent, fmt.Errorf("SEEK_DATA at %d: %w", pos, sErr)
				}
			} else {
				dataStart = nextData
				nextHole, hErr := unix.Seek(fd, dataStart, unix.SEEK_HOLE)
				if hErr != nil {
					if errors.Is(hErr, syscall.EINVAL) || errors.Is(hErr, syscall.EOPNOTSUPP) {
						seekSupported = false
					} else if !errors.Is(hErr, syscall.ENXIO) {
						return totalSent, fmt.Errorf("SEEK_HOLE at %d: %w", dataStart, hErr)
					}
				} else if nextHole > dataStart && nextHole < dataEnd {
					dataEnd = nextHole
				}
			}
		}

		for cur := dataStart; cur < dataEnd; {
			if err := ctx.Err(); err != nil {
				return totalSent, err
			}
			toRead := min(int64(len(buf)), dataEnd-cur)
			n, rErr := f.ReadAt(buf[:toRead], cur)
			if n > 0 {
				if !isAllZeroBytes(buf[:n]) {
					if err := emit(uint64(cur), append([]byte(nil), buf[:n]...)); err != nil {
						return totalSent, err
					}
					totalSent += uint64(n)
				}
				cur += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				pos = fileSize
				break
			}
			if rErr != nil {
				return totalSent, rErr
			}
		}
		if pos < dataEnd {
			pos = dataEnd
		}
	}
	return totalSent, nil
}

func isAllZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func wrapExportStreamErr(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	prefix := fmt.Sprintf(format, args...)
	switch {
	case errors.Is(err, context.Canceled):
		return status.Errorf(codes.Canceled, "%s: %v", prefix, err)
	case errors.Is(err, context.DeadlineExceeded):
		return status.Errorf(codes.DeadlineExceeded, "%s: %v", prefix, err)
	default:
		return status.Errorf(codes.Internal, "%s: %v", prefix, err)
	}
}
