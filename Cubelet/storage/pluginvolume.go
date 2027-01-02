// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

var (
	mountPluginVolumeBind   = unix.Mount
	unmountPluginVolumeBind = unix.Unmount
)

// PluginVolumeBackendInfo is persisted inside StorageInfo.PluginVolumeBackendInfos
// for every volume that was attached via the VolumePlugin framework.
// It carries exactly what is needed to call VolumePlugin.Detach later.
type PluginVolumeBackendInfo struct {
	// VolumeID is the CubeMaster VolumeRecord identifier.
	VolumeID string `json:"volume_id"`
	// Driver is the PluginVolumeSource.driver value used at Attach time.
	Driver string `json:"driver"`
	// HostPath is the host-side path returned by VolumePlugin.Attach.
	HostPath string `json:"host_path"`
	// Metadata is the opaque map returned by VolumePlugin.Attach and passed
	// verbatim back to VolumePlugin.Detach.
	Metadata map[string]string `json:"metadata,omitempty"`
	// BindPath is the per-sandbox bind-mount target created during Attach
	// (e.g. /data/cubelet/hostdir/<sandboxID>/rw/<volName>).
	// Stored so that Detach can unmount it without reconstructing the path.
	BindPath string `json:"bind_path,omitempty"`
}

// attachPluginVolume is called from local.Create for volumes whose VolumeSource
// has a non-nil plugin_volume field, or whose name appears in the
// "plugin-volume-sources" annotation.
//
// On success, a PluginVolumeBackendInfo entry is appended to result so that
// Destroy / CleanUp can later reconstruct the Detach call.
//
// The ref-count for (namespace, volumeID) is incremented via Manager.Attach;
// the pre-attach count is embedded in AttachRequest.RefCount so the plugin
// can decide whether host-level setup is needed (RefCount == 0 → first attach).
// pluginVolumeSourceEntry is one element of the plugin-volume-sources annotation.
type pluginVolumeSourceEntry struct {
	Name        string `json:"name"`
	Driver      string `json:"driver"`
	PrivateData string `json:"private_data"`
}

// lookupPluginVolumeSource returns driver and private_data for volumeName from
// the CubeMaster-injected plugin-volume-sources annotation. ok is false when
// the annotation is missing, malformed, or does not list volumeName.
func lookupPluginVolumeSource(annotations map[string]string, volumeName string) (driver, privateData string, ok bool) {
	if annotations == nil {
		return "", "", false
	}
	raw := annotations[cubebox.AnnotationPluginVolumeSources]
	if raw == "" {
		return "", "", false
	}
	var entries []pluginVolumeSourceEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return "", "", false
	}
	for _, e := range entries {
		if e.Name == volumeName {
			return e.Driver, e.PrivateData, true
		}
	}
	return "", "", false
}

// isPluginVolume reports whether volumeName is listed in the
// "plugin-volume-sources" annotation injected by CubeMaster.
func isPluginVolume(annotations map[string]string, volumeName string) bool {
	_, _, ok := lookupPluginVolumeSource(annotations, volumeName)
	return ok
}

// volumePluginBaseDir returns the configured parent directory that every
// plugin_volume Attach must mount under, falling back to the built-in default.
func (l *local) volumePluginBaseDir() string {
	if l.config != nil && l.config.VolumePluginBaseDir != "" {
		return filepath.Clean(l.config.VolumePluginBaseDir)
	}
	return defaultVolumePluginBaseDir
}

// validateHostPathUnderBase enforces the Cubelet requirement that a plugin's
// returned host_path is an absolute path located strictly inside baseDir.
func validateHostPathUnderBase(hostPath, baseDir string) error {
	if hostPath == "" {
		return fmt.Errorf("plugin returned empty host_path")
	}
	if !filepath.IsAbs(hostPath) {
		return fmt.Errorf("host_path %q is not absolute", hostPath)
	}
	rel, err := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(hostPath))
	if err != nil {
		return fmt.Errorf("host_path %q not under required base dir %q: %w", hostPath, baseDir, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("host_path %q must be a subdirectory of required base dir %q", hostPath, baseDir)
	}
	return nil
}

func (l *local) attachPluginVolume(
	ctx context.Context,
	opts *workflow.CreateContext,
	v *cubebox.Volume,
	result *StorageInfo,
) error {
	// Resolve driver + private_data: first try the plugin-volume-sources
	// annotation (preferred path set by CubeMaster), then fall back to
	// VolumeSource.plugin_volume for driver only.
	volumeName := v.GetName()
	driver, privateData, _ := lookupPluginVolumeSource(opts.ReqInfo.GetAnnotations(), volumeName)

	// Fallback: VolumeSource.plugin_volume (proto field 11).
	if driver == "" {
		source := v.GetVolumeSource()
		// CubeMaster sends an empty source for annotation-only plugin volumes.
		// Count unknown fields too, so a newer source type isn't mistaken for one.
		if source != nil && proto.Size(source) == 0 {
			return fmt.Errorf("volume %q: empty volume_source and no driver specified", volumeName)
		}
		pv := source.GetPluginVolume()
		if pv == nil {
			return nil
		}
		driver = pv.GetDriver()
	}

	if driver == "" {
		return fmt.Errorf("plugin_volume %q: driver is empty", volumeName)
	}

	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return fmt.Errorf("plugin_volume %q: namespace: %w", volumeName, err)
	}

	mgr := volume.Global()
	if !mgr.Has(driver) {
		return fmt.Errorf("plugin_volume %q: no plugin registered for driver %q", volumeName, driver)
	}

	// volumeID == volume.Name (set by CubeMaster when creating the volume spec).
	volumeID := volumeName

	// The plugin must mount the volume under this parent directory; ensure it
	// exists before invoking the plugin so the plugin can create its subdir.
	volumeBaseDir := l.volumePluginBaseDir()
	if err := os.MkdirAll(volumeBaseDir, 0755); err != nil {
		return fmt.Errorf("plugin_volume %q: mkdir base dir %s: %w", volumeName, volumeBaseDir, err)
	}

	req := &volume.AttachRequest{
		SandboxID:     opts.SandboxID,
		Namespace:     ns,
		VolumeID:      volumeID,
		Driver:        driver,
		VolumeBaseDir: volumeBaseDir,
		PrivateData:   privateData,
		// RefCount (pre-attach) filled in by Manager.Attach after Acquire.
	}

	priorAttempt := opts.PluginVolumeAttachAttempted
	opts.PluginVolumeAttachAttempted = true
	opts.PluginVolumeAttachUncertain = true
	res, err := mgr.Attach(ctx, req)
	if err != nil {
		var notStarted *volume.AttachNotStartedError
		var rolledBack *volume.AttachRolledBackError
		if errors.As(err, &notStarted) {
			opts.PluginVolumeAttachAttempted = priorAttempt
			opts.PluginVolumeAttachUncertain = false
		} else if errors.As(err, &rolledBack) {
			opts.PluginVolumeAttachUncertain = false
			// On hotplug, result also lists volumes attached before this call.
			if len(opts.PluginVolumeIDs) == 0 {
				opts.PluginVolumeRollback = []workflow.VolumeRefEvent{}
			}
		}
		return fmt.Errorf("plugin_volume %q (driver=%s): attach: %w", volumeName, driver, err)
	}

	// Record backend info immediately after Attach so create-failure rollback
	// can Detach even if host-path validation or the bind mount fails.
	if result.PluginVolumeBackendInfos == nil {
		result.PluginVolumeBackendInfos = make(map[string]*PluginVolumeBackendInfo)
	}
	result.PluginVolumeBackendInfos[volumeName] = &PluginVolumeBackendInfo{
		VolumeID: volumeID,
		Driver:   driver,
		HostPath: res.HostPath,
		Metadata: res.Metadata,
	}

	opts.PluginVolumeIDs = append(opts.PluginVolumeIDs, volumeID)
	opts.PluginVolumeAttachUncertain = false
	if err := validateHostPathUnderBase(res.HostPath, volumeBaseDir); err != nil {
		return fmt.Errorf("plugin_volume %q (driver=%s): %w", volumeName, driver, err)
	}
	log.G(ctx).Infof("[plugin_volume] attached %q via driver=%s volumeID=%s hostPath=%s refcount_before=%d",
		volumeName, driver, volumeID, res.HostPath, req.RefCount)

	// Bind-mount the plugin's hostPath into the virtiofs share directory so
	// the existing host-dir mount infrastructure carries it into the sandbox VM.
	roStr := "rw"
	readOnly := false
	for _, c := range opts.ReqInfo.GetContainers() {
		for _, vm := range c.GetVolumeMounts() {
			if vm.GetName() == volumeName && vm.GetReadonly() {
				roStr = "ro"
				readOnly = true
			}
		}
	}

	shareDir := filepath.Join(hostDirBasePath, opts.SandboxID, roStr)
	bindDest := filepath.Join(shareDir, volumeName)
	if err := os.MkdirAll(bindDest, 0755); err != nil {
		return fmt.Errorf("plugin_volume %q: mkdir %s: %w", volumeName, bindDest, err)
	}
	flags := uintptr(unix.MS_BIND | unix.MS_REC)
	if err := mountPluginVolumeBind(res.HostPath, bindDest, "", flags, ""); err != nil {
		return fmt.Errorf("plugin_volume %q: bind mount %s -> %s: %w", volumeName, res.HostPath, bindDest, err)
	}
	// Persist BindPath before remount so create rollback can unmount it if
	// the readonly remount fails.
	result.PluginVolumeBackendInfos[volumeName].BindPath = bindDest
	if readOnly {
		roFlags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY)
		if err := mountPluginVolumeBind("", bindDest, "", roFlags, ""); err != nil {
			_ = unmountPluginVolumeBind(bindDest, unix.MNT_DETACH)
			return fmt.Errorf("plugin_volume %q: remount ro %s: %w", volumeName, bindDest, err)
		}
	}
	log.G(ctx).Infof("[plugin_volume] bind-mounted %s -> %s (ro=%v)", res.HostPath, bindDest, readOnly)

	if result.HostDirBackendInfos == nil {
		result.HostDirBackendInfos = make(map[string]*HostDirBackendInfo)
	}
	result.HostDirBackendInfos[volumeName] = &HostDirBackendInfo{
		VolumeName: volumeName,
		ShareDir:   shareDir,
		BindPath:   bindDest,
		ReadOnly:   readOnly,
	}
	return nil
}

func isStaleFuseBind(bindDest string, staleFuseBinds map[string]bool) bool {
	if len(staleFuseBinds) == 0 || bindDest == "" {
		return false
	}
	clean := filepath.Clean(bindDest)
	if staleFuseBinds[clean] {
		return true
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(clean)); err == nil {
		return staleFuseBinds[filepath.Join(parent, filepath.Base(clean))]
	}
	return false
}

// ensureRetainedPluginVolumes re-attaches every plugin volume recorded in
// StorageInfo and re-establishes its per-sandbox bind mount during a local
// sandbox restart. The sandbox is already a holder in refcount.Store, so
// Manager.Attach never bumps Count or triggers a duplicate Master +1 report;
// across a host reboot, refcount.Store's BootID causes Attach to present
// RefCount=0 to the plugin, and staleFuseBinds handles same-boot FUSE daemon
// loss (e.g. a K8s Cubelet container restart).
func (l *local) ensureRetainedPluginVolumes(
	ctx context.Context,
	opts *workflow.CreateContext,
	info *StorageInfo,
	staleFuseBinds map[string]bool,
) (bool, error) {
	if info == nil || len(info.PluginVolumeBackendInfos) == 0 {
		return false, nil
	}

	sandboxID := opts.SandboxID
	if sandboxID == "" {
		sandboxID = info.SandboxID
	}
	ns := info.Namespace
	if ns == "" {
		var err error
		ns, err = namespaces.NamespaceRequired(ctx)
		if err != nil {
			return false, fmt.Errorf("restart plugin volumes: namespace: %w", err)
		}
	}

	mgr := volume.Global()
	volumeBaseDir := l.volumePluginBaseDir()
	if err := os.MkdirAll(volumeBaseDir, 0755); err != nil {
		return false, fmt.Errorf("restart plugin volumes: mkdir base dir %s: %w", volumeBaseDir, err)
	}

	volNames := make([]string, 0, len(info.PluginVolumeBackendInfos))
	for name := range info.PluginVolumeBackendInfos {
		volNames = append(volNames, name)
	}
	sort.Strings(volNames)

	dirty := false
	for _, volName := range volNames {
		pbi := info.PluginVolumeBackendInfos[volName]
		if pbi == nil {
			continue
		}
		volumeID := pbi.VolumeID
		if volumeID == "" {
			volumeID = volName
		}

		annDriver, privateData, _ := lookupPluginVolumeSource(opts.ReqInfo.GetAnnotations(), volName)
		driver := pbi.Driver
		if driver == "" {
			driver = annDriver
		}
		if driver == "" {
			return dirty, fmt.Errorf("plugin_volume %q: driver is empty", volName)
		}
		if !mgr.Has(driver) {
			return dirty, fmt.Errorf("plugin_volume %q: no plugin registered for driver %q", volName, driver)
		}

		var shareDir, bindDest string
		var readOnly bool
		if hbi := info.HostDirBackendInfos[volName]; hbi != nil {
			shareDir = hbi.ShareDir
			bindDest = hbi.BindPath
			readOnly = hbi.ReadOnly
		} else {
			for _, c := range opts.ReqInfo.GetContainers() {
				for _, vm := range c.GetVolumeMounts() {
					if vm.GetName() == volName && vm.GetReadonly() {
						readOnly = true
					}
				}
			}
		}
		if bindDest == "" {
			bindDest = pbi.BindPath
		}
		if bindDest == "" {
			roStr := "rw"
			if readOnly {
				roStr = "ro"
			}
			shareDir = filepath.Join(hostDirBasePath, sandboxID, roStr)
			bindDest = filepath.Join(shareDir, volName)
		} else if shareDir == "" {
			shareDir = filepath.Dir(bindDest)
		}

		req := &volume.AttachRequest{
			SandboxID:      sandboxID,
			Namespace:      ns,
			VolumeID:       volumeID,
			Driver:         driver,
			VolumeBaseDir:  volumeBaseDir,
			PrivateData:    privateData,
			ForceHostMount: isStaleFuseBind(bindDest, staleFuseBinds),
		}
		res, err := mgr.Attach(ctx, req)
		if err != nil {
			return dirty, fmt.Errorf("plugin_volume %q (driver=%s): restart attach: %w", volName, driver, err)
		}
		if err := validateHostPathUnderBase(res.HostPath, volumeBaseDir); err != nil {
			return dirty, fmt.Errorf("plugin_volume %q (driver=%s): %w", volName, driver, err)
		}
		log.G(ctx).Infof("[plugin_volume] restart attached %q via driver=%s volumeID=%s hostPath=%s refcount_before=%d force=%v",
			volName, driver, volumeID, res.HostPath, req.RefCount, req.ForceHostMount)

		if err := os.MkdirAll(bindDest, 0755); err != nil {
			return dirty, fmt.Errorf("plugin_volume %q: mkdir %s: %w", volName, bindDest, err)
		}
		flags := uintptr(unix.MS_BIND | unix.MS_REC)
		if err := mountPluginVolumeBind(res.HostPath, bindDest, "", flags, ""); err != nil {
			return dirty, fmt.Errorf("plugin_volume %q: bind mount %s -> %s: %w", volName, res.HostPath, bindDest, err)
		}
		if readOnly {
			roFlags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY)
			if err := mountPluginVolumeBind("", bindDest, "", roFlags, ""); err != nil {
				_ = unmountPluginVolumeBind(bindDest, unix.MNT_DETACH)
				return dirty, fmt.Errorf("plugin_volume %q: remount ro %s: %w", volName, bindDest, err)
			}
		}
		log.G(ctx).Infof("[plugin_volume] restart bind-mounted %s -> %s (ro=%v)", res.HostPath, bindDest, readOnly)

		if pbi.HostPath != res.HostPath || pbi.BindPath != bindDest || !maps.Equal(pbi.Metadata, res.Metadata) {
			pbi.HostPath = res.HostPath
			pbi.BindPath = bindDest
			pbi.Metadata = res.Metadata
			dirty = true
		}
		if info.HostDirBackendInfos == nil {
			info.HostDirBackendInfos = make(map[string]*HostDirBackendInfo)
		}
		existing := info.HostDirBackendInfos[volName]
		if existing == nil || existing.ShareDir != shareDir || existing.BindPath != bindDest || existing.ReadOnly != readOnly || existing.VolumeName != volName {
			info.HostDirBackendInfos[volName] = &HostDirBackendInfo{
				VolumeName: volName,
				ShareDir:   shareDir,
				BindPath:   bindDest,
				ReadOnly:   readOnly,
			}
			dirty = true
		}
	}
	return dirty, nil
}

// detachPluginVolumes is called from local.destroy (and from Init during
// restart cleanup) for all plugin_volume entries in info.PluginVolumeBackendInfos.
//
// For each volume Manager.Detach releases the local ref-count, invokes the
// plugin, and rolls the count back if the plugin fails. The plugin receives
// the post-detach count in DetachRequest.RefCount so it can decide whether to
// tear down host-level resources (RefCount == 0 → last detach).
//
// Errors are collected and returned together so that one failing plugin does
// not prevent other volumes from being cleaned up.
func (l *local) detachPluginVolumes(
	ctx context.Context,
	info *StorageInfo,
	opts *workflow.DestroyContext,
) error {
	if len(info.PluginVolumeBackendInfos) == 0 {
		return nil
	}

	mgr := volume.Global()
	var errs []error
	var create *workflow.CreateContext
	if opts != nil {
		create = opts.CreateVolumeRollback
	}
	if create != nil {
		if info.SandboxID != create.SandboxID {
			return fmt.Errorf("rollback storage metadata belongs to sandbox %q", info.SandboxID)
		}
		for _, id := range create.PluginVolumeIDs {
			if pbi := info.PluginVolumeBackendInfos[id]; pbi == nil || pbi.VolumeID != id {
				return fmt.Errorf("rollback storage metadata missing plugin volume %q", id)
			}
		}
	}

	for volName, pbi := range info.PluginVolumeBackendInfos {
		req := &volume.DetachRequest{
			SandboxID:             info.SandboxID,
			Namespace:             info.Namespace,
			VolumeID:              pbi.VolumeID,
			Driver:                pbi.Driver,
			Metadata:              pbi.Metadata,
			RequireRecordedHolder: create != nil,
			// RefCount (post-detach) filled in by Manager.Detach after Release.
		}
		if err := mgr.Detach(ctx, req); err != nil {
			log.G(ctx).Errorf("[plugin_volume] detach %q (driver=%s volumeID=%s) failed: %v",
				volName, pbi.Driver, pbi.VolumeID, err)
			errs = append(errs, fmt.Errorf("plugin_volume %q (driver=%s): detach: %w",
				volName, pbi.Driver, err))
			// Manager.Detach rolls back the local ref-count on plugin failure and
			// clears NodeRefLastDetach — do not report 1→0 to CubeMaster.
		} else {
			log.G(ctx).Infof("[plugin_volume] detached %q (driver=%s volumeID=%s) refcount_after=%d",
				volName, pbi.Driver, pbi.VolumeID, req.RefCount)

			// Report a 1→0 node-level transition only after a successful Detach.
			// A waiting Create can report this release even if the +1 came
			// from a different successful holder of the same mount.
			if opts != nil && (!opts.IsRollBack || create != nil) && req.NodeRefLastDetach {
				opts.VolumeRefEvents = append(opts.VolumeRefEvents, workflow.VolumeRefEvent{
					VolumeID:            pbi.VolumeID,
					Referenced:          0,
					CreateReportClaimed: req.CreateReportClaimed,
				})
			}
		}

		// Unmount the per-sandbox bind mount that was created during attach.
		// The host-level FUSE mount (pbi.HostPath) is intentionally left
		// mounted — it is shared across all sandboxes using the same volume.
		if pbi.BindPath != "" {
			if err := unix.Unmount(pbi.BindPath, unix.MNT_DETACH); err != nil {
				log.G(ctx).Warnf("[plugin_volume] unmount bind %q failed (ignored): %v", pbi.BindPath, err)
				if create != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
					errs = append(errs, fmt.Errorf("unmount plugin volume bind %q: %w", pbi.BindPath, err))
				}
			} else {
				log.G(ctx).Infof("[plugin_volume] unmounted bind %q", pbi.BindPath)
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("detachPluginVolumes: %v", errs)
	}
	if create != nil {
		create.PluginVolumeRollback = append([]workflow.VolumeRefEvent{}, opts.VolumeRefEvents...)
	}
	return nil
}

// HotplugPrepare is the node-side result of preparing one hotplug. Master
// uses RolledBack / NotStarted to settle the volume reservation. Neither flag
// means the outcome is unknown and the reservation must stay.
type HotplugPrepare struct {
	BindPath   string
	Added      bool
	RolledBack bool
	NotStarted bool
	Events     []workflow.VolumeRefEvent
}

// PrepareHotplugPluginVolume attaches one plugin volume to a running sandbox
// and records it in the sandbox storage info, using the same bind path and
// refcount as a volume mounted at create. Added is false when that record
// was already there.
func PrepareHotplugPluginVolume(ctx context.Context, sandboxID, namespace, volumeID, driver, privateData, containerPath string, readOnly bool) (HotplugPrepare, error) {
	if localStorage == nil || localStorage.db == nil {
		return HotplugPrepare{NotStarted: true}, fmt.Errorf("storage is not ready")
	}
	info, err := localStorage.readBackendFileInfoRaw(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) {
			return HotplugPrepare{NotStarted: true}, fmt.Errorf("sandbox storage info not found")
		}
		return HotplugPrepare{}, err
	}
	if info.PluginVolumeBackendInfos == nil {
		info.PluginVolumeBackendInfos = map[string]*PluginVolumeBackendInfo{}
	}
	if existing := info.PluginVolumeBackendInfos[volumeID]; existing != nil {
		if host := info.HostDirBackendInfos[volumeID]; host != nil && host.ReadOnly != readOnly {
			return HotplugPrepare{NotStarted: true}, fmt.Errorf("volume %s is already attached readonly=%v", volumeID, host.ReadOnly)
		}
		if existing.BindPath == "" {
			return HotplugPrepare{NotStarted: true}, fmt.Errorf("volume %s is attached without a bind path", volumeID)
		}
		return HotplugPrepare{BindPath: existing.BindPath}, nil
	}

	ns, ok := namespaces.Namespace(ctx)
	if !ok || ns == "" {
		ns = namespace
		if ns == "" {
			return HotplugPrepare{NotStarted: true}, fmt.Errorf("sandbox namespace is empty")
		}
		ctx = namespaces.WithNamespace(ctx, ns)
	}
	if info.Namespace == "" {
		info.Namespace = ns
	}
	if info.SandboxID == "" {
		info.SandboxID = sandboxID
	}

	raw, err := json.Marshal([]pluginVolumeSourceEntry{{
		Name:        volumeID,
		Driver:      driver,
		PrivateData: privateData,
	}})
	if err != nil {
		return HotplugPrepare{NotStarted: true}, err
	}
	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: map[string]string{
				cubebox.AnnotationPluginVolumeSources: string(raw),
			},
			Containers: []*cubebox.ContainerConfig{{
				VolumeMounts: []*cubebox.VolumeMounts{{
					Name:          volumeID,
					ContainerPath: containerPath,
					Readonly:      readOnly,
				}},
			}},
		},
	}
	vol := &cubebox.Volume{Name: volumeID, VolumeSource: &cubebox.VolumeSource{}}
	if err := localStorage.attachPluginVolume(ctx, opts, vol, info); err != nil {
		return hotplugAttachFailure(ctx, sandboxID, volumeID, info, opts, err)
	}
	recorded := info.PluginVolumeBackendInfos[volumeID]
	if recorded == nil || recorded.BindPath == "" {
		prepared, rerr := hotplugAttachFailure(ctx, sandboxID, volumeID, info, opts, fmt.Errorf("volume %s attach did not record a bind path", volumeID))
		if rerr == nil {
			return prepared, fmt.Errorf("volume %s attach did not record a bind path", volumeID)
		}
		return prepared, rerr
	}
	if err := localStorage.writeBackendFileInfo(ctx, sandboxID, info); err != nil {
		prepared, rerr := hotplugAttachFailure(ctx, sandboxID, volumeID, info, opts, err)
		if rerr != nil {
			return prepared, rerr
		}
		return prepared, err
	}
	return HotplugPrepare{BindPath: recorded.BindPath, Added: true}, nil
}

func hotplugAttachFailure(ctx context.Context, sandboxID, volumeID string, info *StorageInfo, opts *workflow.CreateContext, cause error) (HotplugPrepare, error) {
	var notStarted *volume.AttachNotStartedError
	if errors.As(cause, &notStarted) || (opts != nil && !opts.PluginVolumeAttachAttempted) {
		return HotplugPrepare{NotStarted: true}, cause
	}
	if info != nil && info.PluginVolumeBackendInfos[volumeID] != nil {
		events, rerr := releaseHotplugBackend(ctx, info, volumeID)
		if rerr != nil {
			_ = localStorage.writeBackendFileInfo(ctx, sandboxID, info)
			return HotplugPrepare{}, cause
		}
		if werr := localStorage.writeBackendFileInfo(ctx, sandboxID, info); werr != nil {
			return HotplugPrepare{}, werr
		}
		return HotplugPrepare{RolledBack: true, Events: events}, cause
	}
	if opts != nil && opts.PluginVolumeRollback != nil {
		return HotplugPrepare{RolledBack: true, Events: append([]workflow.VolumeRefEvent{}, opts.PluginVolumeRollback...)}, cause
	}
	return HotplugPrepare{}, cause
}

// ReleaseHotplugPluginVolume detaches one plugin volume this hotplug call
// added and drops it from the stored storage info. A volume that was already
// attached before the call is left for sandbox destroy. The returned events
// are the node refcount transitions Master must apply; a nil error with
// RolledBack false is not used — callers treat a returned error as unknown.
func ReleaseHotplugPluginVolume(ctx context.Context, sandboxID, volumeID string) ([]workflow.VolumeRefEvent, error) {
	if localStorage == nil || localStorage.db == nil {
		return nil, fmt.Errorf("storage is not ready")
	}
	info, err := localStorage.readBackendFileInfoRaw(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if info.PluginVolumeBackendInfos[volumeID] == nil {
		return nil, nil
	}
	events, err := releaseHotplugBackend(ctx, info, volumeID)
	if err != nil {
		return nil, err
	}
	if err := localStorage.writeBackendFileInfo(ctx, sandboxID, info); err != nil {
		return nil, err
	}
	return events, nil
}

// HotplugPluginVolumeAttached reports whether sandbox storage info records the volume.
func HotplugPluginVolumeAttached(ctx context.Context, sandboxID, volumeID string) (bool, error) {
	if localStorage == nil || localStorage.db == nil {
		return false, fmt.Errorf("storage is not ready")
	}
	info, err := localStorage.readBackendFileInfoRaw(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) {
			return false, nil
		}
		return false, err
	}
	return info.PluginVolumeBackendInfos[volumeID] != nil, nil
}

func releaseHotplugBackend(ctx context.Context, info *StorageInfo, volumeID string) ([]workflow.VolumeRefEvent, error) {
	pbi := info.PluginVolumeBackendInfos[volumeID]
	if pbi == nil {
		return nil, nil
	}
	one := &StorageInfo{
		SandboxID: info.SandboxID,
		Namespace: info.Namespace,
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			volumeID: pbi,
		},
	}
	create := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: info.SandboxID},
		PluginVolumeIDs:  []string{volumeID},
	}
	if err := localStorage.detachPluginVolumes(ctx, one, &workflow.DestroyContext{
		BaseWorkflowInfo:     workflow.BaseWorkflowInfo{IsRollBack: true},
		CreateVolumeRollback: create,
	}); err != nil {
		log.G(ctx).Errorf("[plugin_volume] roll back hotplug %s: %v", volumeID, err)
		return nil, err
	}
	delete(info.PluginVolumeBackendInfos, volumeID)
	if info.HostDirBackendInfos != nil {
		delete(info.HostDirBackendInfos, volumeID)
	}
	return append([]workflow.VolumeRefEvent{}, create.PluginVolumeRollback...), nil
}
