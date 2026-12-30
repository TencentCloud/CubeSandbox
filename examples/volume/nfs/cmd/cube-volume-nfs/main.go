// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// cube-volume-nfs attaches NFS directories through the binary Volume hook.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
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

type options struct {
	op, id, namespace, baseDir, metadata string
	privateData                          string
	refCount                             int64
}

type result struct {
	HostPath    string            `json:"host_path,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	PrivateData string            `json:"private_data,omitempty"`
	Error       string            `json:"error"`
	ErrorKind   string            `json:"error_kind,omitempty"`
}

func main() {
	var o options
	flag.StringVar(&o.op, "op", "", "create, destroy, attach or detach")
	flag.StringVar(&o.id, "volume-id", "", "CubeSandbox volume ID")
	flag.StringVar(&o.namespace, "namespace", "", "Cubelet namespace")
	flag.StringVar(&o.baseDir, "volume-base-dir", "", "Cubelet volume base directory")
	flag.StringVar(&o.metadata, "metadata", "", "metadata from Attach")
	flag.Int64Var(&o.refCount, "ref-count", 0, "Cubelet local reference count")
	flag.String("name", "", "volume name")
	flag.String("sandbox-id", "", "sandbox ID")
	flag.StringVar(&o.privateData, "private-data", "", "volume binding returned by Create")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := run(ctx, o)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		res = errorResult(o.op, err)
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(res); encodeErr != nil {
		fmt.Fprintln(os.Stderr, encodeErr)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) (result, error) {
	if !volumeIDPattern.MatchString(o.id) {
		return result{}, &invalidArgumentError{message: "invalid NFS volume ID"}
	}
	switch o.op {
	case "create":
		binding, err := claimVolume(os.Getenv("CUBE_NFS_CONTROL_ROOT"), o.id)
		if err != nil {
			return result{}, err
		}
		return result{PrivateData: binding}, nil
	case "destroy":
		// Leave the external data and its claim together. A new registration
		// must use an unclaimed directory, even after this record is removed.
		return result{}, nil
	case "attach":
		if !bindingPattern.MatchString(o.privateData) {
			return result{}, errors.New("NFS volume registration has no valid binding")
		}
		return attach(ctx, o)
	case "detach":
		return result{}, detach(ctx, o)
	default:
		return result{}, fmt.Errorf("unknown hook operation %q", o.op)
	}
}

// nfsVersion resolves CUBE_NFS_VERSION: 3, 4, 4.0, 4.1, or 4.2. The default
// stays 3 so existing deployments keep their protocol and mount semantics.
// Pinning the version instead of letting mount.nfs negotiate keeps the
// mountinfo check able to expect one exact filesystem type and option set.
// Only Attach reads it: Create and Destroy run on CubeMaster where the
// version is irrelevant, and Detach uses the version recorded at attach time.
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
	// mountinfo uses the resolved path. Cubelet checks the returned path
	// against the configured spelling of its volume base directory.
	return base, target, filepath.Join(logical, dataDirName), err
}

func attach(ctx context.Context, o options) (_ result, err error) {
	version, err := nfsVersion()
	if err != nil {
		return result{}, err
	}
	source, err := volumeSource(os.Getenv("CUBE_NFS_EXPORT"), o.id)
	if err != nil {
		return result{}, err
	}
	base, target, hostPath, err := attachmentPaths(o.baseDir, o.namespace, o.id)
	if err != nil {
		return result{}, err
	}
	mounted, err := verifyMount(target, source, version)
	if err != nil {
		return result{}, err
	}
	if !mounted {
		// Attach rolls back every host-side change it made on failure: unmount
		// when the mount may exist and remove the directories it created.
		var created []string
		rollback := func(cause error) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if active, _ := verifyMount(target, source, version); active {
				cause = errors.Join(cause, command(cleanup, "umount", "-i", "--", target))
			}
			for i := len(created) - 1; i >= 0; i-- {
				if err := os.Remove(created[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
					cause = errors.Join(cause, fmt.Errorf("remove %s: %w", created[i], err))
				}
			}
			return cause
		}
		// The manager serializes Attach/Detach. Use namespace-specific
		// mountpoints because its persisted reference count is namespaced.
		for _, dir := range []string{filepath.Dir(target), target} {
			err := os.Mkdir(dir, 0700)
			if err != nil && !errors.Is(err, os.ErrExist) {
				return result{}, rollback(err)
			}
			if err == nil {
				created = append(created, dir)
			}
			if err := requireDirectory(dir); err != nil {
				return result{}, rollback(err)
			}
		}
		// Run the NFS helper directly so a timeout stops the helper itself.
		// The node mount is shared. Cubelet sets read-only on the per-sandbox bind mount.
		if err := command(ctx, "mount.nfs", source, target, "-o", mountOptions(version)); err != nil {
			return result{}, rollback(err)
		}
		if ok, err := verifyMount(target, source, version); err != nil || !ok {
			return result{}, rollback(errors.Join(errors.New("NFS mount verification failed"), err))
		}
		defer func() {
			if err != nil {
				err = rollback(err)
			}
		}()
	}
	if err := validateBinding(target, o.privateData); err != nil {
		return result{}, err
	}
	if err := requireDirectory(filepath.Join(target, dataDirName)); err != nil {
		return result{}, err
	}
	return result{HostPath: hostPath, Metadata: map[string]string{"base_dir": base, "source": source, "nfs_vers": version}}, nil
}

func detach(ctx context.Context, o options) error {
	return detachWith(ctx, o, verifyMount, command)
}

func detachWith(ctx context.Context, o options, verify func(string, string, string) (bool, error), unmount func(context.Context, string, ...string) error) error {
	if o.refCount > 0 {
		return nil
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(o.metadata), &meta); err != nil {
		return fmt.Errorf("invalid NFS attachment metadata: %w", err)
	}
	// Detach must unmount what Attach actually mounted, not what the current
	// environment would mount: a Cubelet may change or drop CUBE_NFS_VERSION
	// while attachments from the old version are still live.
	version, err := recordedVersion(meta["nfs_vers"])
	if err != nil {
		return err
	}
	target, err := mountPath(meta["base_dir"], o.namespace, o.id)
	if err != nil {
		return err
	}
	// A worker may still need to detach a mount made before bindings were
	// introduced. Those attachments recorded the data subdirectory as source.
	volumeDir := meta["source"]
	if strings.HasSuffix(volumeDir, "/"+o.id+"/"+dataDirName) {
		volumeDir = strings.TrimSuffix(volumeDir, "/"+dataDirName)
	}
	// Recover the export by dropping the ID path component. path.Dir keeps
	// the NFSv4 pseudoroot intact: TrimSuffix would strip its only slash
	// together with the ID and leave an invalid "server:" spelling behind.
	server, exportPath, _ := strings.Cut(volumeDir, ":")
	export := server + ":" + path.Dir(exportPath)
	source, err := volumeSource(export, o.id)
	if err != nil || source != volumeDir {
		return errors.New("invalid NFS attachment source")
	}
	mounted, err := verify(target, meta["source"], version)
	if err != nil {
		return err
	}
	if mounted {
		if err := unmount(ctx, "umount", "-i", "--", target); err != nil {
			return err
		}
	}
	// Remove only the empty local mountpoint. The published data stays in NFS.
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove empty NFS mountpoint: %w", err)
	}
	return nil
}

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
