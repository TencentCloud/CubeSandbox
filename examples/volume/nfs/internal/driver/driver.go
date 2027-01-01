// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package driver implements the four volume-plugin hooks with no dependency
// on the transport: the binary entry (CLI flags + stdout JSON) and the rpc
// entry (gRPC services over the plugin socket) are both thin adapters over
// this package. All semantics — idempotency, version recording, mount
// verification, claiming — live here exactly once.
//
// Backend layout:
//
//	remote: <CUBE_NFS_EXPORT>/<volume-id>          (NFSv4: pseudoroot-relative)
//	local : <volume-base-dir>/nfs-<namespace-hash>/<volume-id>/data   (host_path)
package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	volumeIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	// The path after the colon may be empty for the NFSv4 pseudoroot (server:/).
	exportPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*:(/[a-zA-Z0-9/_.-]*)$`)
	unescapeMount = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
)

// InvalidArgumentError marks caller errors. Both adapters map it to a public
// bad-request signal: error_kind "invalid_argument" in the binary protocol,
// codes.InvalidArgument in the gRPC protocol.
type InvalidArgumentError struct {
	message string
	cause   error
}

func (e *InvalidArgumentError) Error() string { return e.message }
func (e *InvalidArgumentError) Unwrap() error { return e.cause }

// Options carries the mount-operation seams used by tests. A nil field
// selects the real mount.nfs / umount / mountinfo implementation.
type Options struct {
	Verify  func(target, source, version string) (bool, error)
	Mount   func(ctx context.Context, source, target, options string) error
	Unmount func(ctx context.Context, target string) error
}

// Driver is the shared hook core. It is stateless beyond the injected
// operations, so one instance may serve a per-invocation CLI process or a
// long-running rpc daemon. Environment variables are read per hook call:
// CUBE_NFS_CONTROL_ROOT by Create, CUBE_NFS_EXPORT and CUBE_NFS_VERSION by
// Attach. Only Attach resolves the version; Create and Destroy run on
// CubeMaster where the version is irrelevant, and Detach uses the version
// recorded in the attachment metadata.
type Driver struct {
	verify  func(target, source, version string) (bool, error)
	mount   func(ctx context.Context, source, target, options string) error
	unmount func(ctx context.Context, target string) error
}

// New returns a Driver for opts, filling in the real mount operations for
// any seam left nil.
func New(opts Options) *Driver {
	return &Driver{
		verify:  opts.Verify,
		mount:   opts.Mount,
		unmount: opts.Unmount,
	}
}

func (d *Driver) verifyMount(target, source, version string) (bool, error) {
	if d.verify != nil {
		return d.verify(target, source, version)
	}
	return verifyMount(target, source, version)
}

func (d *Driver) mountVolume(ctx context.Context, source, target, options string) error {
	if d.mount != nil {
		return d.mount(ctx, source, target, options)
	}
	return command(ctx, "mount.nfs", source, target, "-o", options)
}

func (d *Driver) unmountVolume(ctx context.Context, target string) error {
	if d.unmount != nil {
		return d.unmount(ctx, target)
	}
	return command(ctx, "umount", "-i", "--", target)
}

// ---- Controller hooks ------------------------------------------------------

type CreateParams struct {
	VolumeID string
}

type CreateResult struct {
	PrivateData string
}

type DestroyParams struct {
	VolumeID    string
	PrivateData string // binding from Create; forwarded on create-failure rollback
}

// Create claims the pre-provisioned <id>/data directory under
// CUBE_NFS_CONTROL_ROOT and returns the binding token as private data.
func (d *Driver) Create(ctx context.Context, p CreateParams) (CreateResult, error) {
	if !volumeIDPattern.MatchString(p.VolumeID) {
		return CreateResult{}, &InvalidArgumentError{message: "invalid NFS volume ID"}
	}
	binding, err := claimVolume(os.Getenv("CUBE_NFS_CONTROL_ROOT"), p.VolumeID)
	if err != nil {
		return CreateResult{}, err
	}
	return CreateResult{PrivateData: binding}, nil
}

// Destroy leaves the external data and its claim together. A new
// registration must use an unclaimed directory, even after this record is
// removed.
func (d *Driver) Destroy(ctx context.Context, p DestroyParams) error {
	if !volumeIDPattern.MatchString(p.VolumeID) {
		return &InvalidArgumentError{message: "invalid NFS volume ID"}
	}
	return nil
}

// ---- Node hooks ------------------------------------------------------------

type AttachParams struct {
	SandboxID   string // accepted for protocol parity; unused
	Namespace   string
	VolumeID    string
	RefCount    int64  // pre-attach count on this node
	BaseDir     string // required; the caller (Cubelet) always supplies it
	PrivateData string // volume binding returned by Create
}

type AttachResult struct {
	HostPath string
	Metadata map[string]string
}

type DetachParams struct {
	SandboxID string // accepted for protocol parity; unused
	Namespace string
	VolumeID  string
	RefCount  int64             // post-detach count on this node
	Metadata  map[string]string // exact map returned by Attach
}

// Attach mounts the per-volume NFS directory on this node (RefCount==0)
// or returns the existing host_path (RefCount>0, mount reused). The
// manager serializes Attach/Detach per volume.
func (d *Driver) Attach(ctx context.Context, p AttachParams) (AttachResult, error) {
	if !volumeIDPattern.MatchString(p.VolumeID) {
		return AttachResult{}, &InvalidArgumentError{message: "invalid NFS volume ID"}
	}
	if !bindingPattern.MatchString(p.PrivateData) {
		return AttachResult{}, errors.New("NFS volume registration has no valid binding")
	}
	version, err := nfsVersion()
	if err != nil {
		return AttachResult{}, err
	}
	return d.attach(ctx, p, version)
}

func (d *Driver) attach(ctx context.Context, p AttachParams, version string) (_ AttachResult, err error) {
	source, err := volumeSource(os.Getenv("CUBE_NFS_EXPORT"), p.VolumeID)
	if err != nil {
		return AttachResult{}, err
	}
	base, target, hostPath, err := attachmentPaths(p.BaseDir, p.Namespace, p.VolumeID)
	if err != nil {
		return AttachResult{}, err
	}
	mounted, err := d.verifyMount(target, source, version)
	if err != nil {
		return AttachResult{}, err
	}
	if !mounted {
		// Use namespace-specific mountpoints because the manager's persisted
		// reference count is namespaced.
		for _, dir := range []string{filepath.Dir(target), target} {
			if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return AttachResult{}, err
			}
			if err := requireDirectory(dir); err != nil {
				return AttachResult{}, err
			}
		}
		// The node mount is shared. The caller sets read-only on the
		// per-sandbox bind mount.
		if err := d.mountVolume(ctx, source, target, mountOptions(version)); err != nil {
			return AttachResult{}, err
		}
		defer func() {
			if err != nil {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				err = errors.Join(err, d.unmountVolume(cleanup, target))
			}
		}()
		if ok, err := d.verifyMount(target, source, version); err != nil || !ok {
			return AttachResult{}, errors.Join(errors.New("NFS mount verification failed"), err)
		}
	}
	if err := validateBinding(target, p.PrivateData); err != nil {
		return AttachResult{}, err
	}
	if err := requireDirectory(filepath.Join(target, dataDirName)); err != nil {
		return AttachResult{}, err
	}
	return AttachResult{HostPath: hostPath, Metadata: map[string]string{"base_dir": base, "source": source, "nfs_vers": version}}, nil
}

// Detach unmounts the per-volume NFS mount when this node's RefCount reaches
// 0 (last local user gone; data is preserved until destroy). RefCount>0 is a
// no-op. Detach must unmount what Attach actually mounted: the version comes
// from the recorded metadata, not the current environment, so a node may
// change or drop CUBE_NFS_VERSION while attachments from the old version are
// still live. Metadata recorded before the field existed mounted NFSv3.
func (d *Driver) Detach(ctx context.Context, p DetachParams) error {
	if !volumeIDPattern.MatchString(p.VolumeID) {
		return &InvalidArgumentError{message: "invalid NFS volume ID"}
	}
	if p.RefCount > 0 {
		return nil
	}
	version, err := recordedVersion(p.Metadata["nfs_vers"])
	if err != nil {
		return err
	}
	target, err := mountPath(p.Metadata["base_dir"], p.Namespace, p.VolumeID)
	if err != nil {
		return err
	}
	// A node may still need to detach a mount made before bindings were
	// introduced. Those attachments recorded the data subdirectory as source.
	volumeDir := p.Metadata["source"]
	if strings.HasSuffix(volumeDir, "/"+p.VolumeID+"/"+dataDirName) {
		volumeDir = strings.TrimSuffix(volumeDir, "/"+dataDirName)
	}
	// Recover the export by dropping the ID path component. path.Dir keeps
	// the NFSv4 pseudoroot intact: TrimSuffix would strip its only slash
	// together with the ID and leave an invalid "server:" spelling behind.
	server, exportPath, _ := strings.Cut(volumeDir, ":")
	export := server + ":" + path.Dir(exportPath)
	source, err := volumeSource(export, p.VolumeID)
	if err != nil || source != volumeDir {
		return errors.New("invalid NFS attachment source")
	}
	mounted, err := d.verifyMount(target, p.Metadata["source"], version)
	if err != nil {
		return err
	}
	if mounted {
		if err := d.unmountVolume(ctx, target); err != nil {
			return err
		}
	}
	// Remove only the empty local mountpoint. The published data stays in NFS.
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove empty NFS mountpoint: %w", err)
	}
	return nil
}

// ---- Version resolution ----------------------------------------------------

// nfsVersion resolves CUBE_NFS_VERSION: 3, 4, 4.0, 4.1, or 4.2. The default
// stays 3 so existing deployments keep their protocol and mount semantics.
// Pinning the version instead of letting mount.nfs negotiate keeps the
// mountinfo check able to expect one exact filesystem type and option set.
func nfsVersion() (string, error) {
	switch v := os.Getenv("CUBE_NFS_VERSION"); v {
	case "":
		return "3", nil
	case "4":
		return "4.0", nil
	case "3", "4.0", "4.1", "4.2":
		return v, nil
	default:
		return "", fmt.Errorf("CUBE_NFS_VERSION must be 3, 4.0, 4.1 or 4.2 (got %q)", v)
	}
}

// recordedVersion validates the protocol version an attachment was mounted
// with. Attachments from before this field existed mounted NFSv3, so an
// absent version defaults to 3 instead of failing the detach.
func recordedVersion(v string) (string, error) {
	switch v {
	case "":
		return "3", nil
	case "3", "4.0", "4.1", "4.2":
		return v, nil
	default:
		return "", fmt.Errorf("invalid NFS attachment metadata: unsupported recorded version %q", v)
	}
}

// mountFSType is the filesystem type the kernel registers the mount under.
// NFSv4.0 and later minors mount as nfs4; v3 mounts as nfs.
func mountFSType(version string) string {
	if version == "3" {
		return "nfs"
	}
	return "nfs4"
}

// mountOptions pins the protocol version; every other flag is shared.
func mountOptions(version string) string {
	return "rw,nosuid,nodev,vers=" + version + ",proto=tcp,hard,fg,retry=0"
}

// ---- Paths -----------------------------------------------------------------

func volumeSource(export, id string) (string, error) {
	server, exportPath, _ := strings.Cut(export, ":")
	if !exportPattern.MatchString(export) || path.Clean(exportPath) != exportPath {
		return "", errors.New("CUBE_NFS_EXPORT must be a canonical NFS server:/export path")
	}
	// path.Join keeps the spelling canonical for the NFSv4 pseudoroot too:
	// server:/ plus a volume ID mounts server:/<id> below the export.
	return server + ":" + path.Join(exportPath, id), nil
}

func mountPath(base, namespace, id string) (string, error) {
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || namespace == "" {
		return "", errors.New("invalid volume base directory or namespace")
	}
	ns := sha256.Sum256([]byte(namespace))
	return filepath.Join(base, fmt.Sprintf("nfs-%x", ns[:8]), id), nil
}

func attachmentPaths(baseDir, namespace, id string) (base, target, hostPath string, err error) {
	logical, err := mountPath(filepath.Clean(baseDir), namespace, id)
	if err != nil {
		return "", "", "", err
	}
	base, err = filepath.EvalSymlinks(baseDir)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve Cubelet volume base: %w", err)
	}
	target, err = mountPath(base, namespace, id)
	// mountinfo uses the resolved path. The caller checks the returned path
	// against the configured spelling of its volume base directory.
	return base, target, filepath.Join(logical, dataDirName), err
}

// ---- Mount inspection ------------------------------------------------------

func verifyMount(target, source, version string) (bool, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	return matchMount(string(data), target, source, version)
}

func matchMount(data, target, source, version string) (bool, error) {
	fstype := mountFSType(version)
	found := false
	for line := range strings.Lines(data) {
		before, after, ok := strings.Cut(line, " - ")
		left, right := strings.Fields(before), strings.Fields(after)
		if !ok || len(left) < 6 || len(right) < 3 || unescapeMount.Replace(left[4]) != target {
			continue
		}
		// The pinned version shows up both as the filesystem type (nfs4 for
		// every 4.x minor) and as the superblock vers= option, so a mount
		// made with vers=4.0 is never reused when 4.1 was pinned.
		if found || right[0] != fstype || unescapeMount.Replace(right[1]) != source ||
			!strings.Contains(","+left[5]+",", ",rw,") ||
			!strings.Contains(","+right[2]+",", ",rw,") ||
			!strings.Contains(","+right[2]+",", ",vers="+version+",") {
			return false, errors.New("NFS mountpoint does not match the expected read-write mount")
		}
		found = true
	}
	return found, nil
}

func command(ctx context.Context, binary string, args ...string) error {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s failed: %w (%s)", filepath.Base(binary), err, strings.TrimSpace(string(out)))
	}
	return nil
}
