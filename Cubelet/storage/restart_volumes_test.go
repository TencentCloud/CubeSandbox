// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/plugin"
	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

type restartTestPlugin struct {
	volume.VolumePlugin
	name string

	mu     sync.Mutex
	calls  []volume.AttachRequest
	attach func(ctx context.Context, req *volume.AttachRequest) (*volume.AttachResult, error)
}

func (p *restartTestPlugin) Name() string { return p.name }

func (p *restartTestPlugin) Attach(ctx context.Context, req *volume.AttachRequest) (*volume.AttachResult, error) {
	p.mu.Lock()
	p.calls = append(p.calls, *req)
	fn := p.attach
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &volume.AttachResult{}, nil
}

func (*restartTestPlugin) Detach(context.Context, *volume.DetachRequest) error { return nil }
func (*restartTestPlugin) Close() error                                        { return nil }

type recordedMountCall struct {
	source string
	target string
	flags  uintptr
}

type testPluginVolumeSource struct {
	Name        string `json:"name"`
	Driver      string `json:"driver"`
	PrivateData string `json:"private_data,omitempty"`
}

func setupRestartVolumeTestEnv(t *testing.T) (*local, *refcount.Store, string, *[]recordedMountCall, *[]string) {
	t.Helper()

	root := t.TempDir()
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	cfg.VolumePluginBaseDir = filepath.Join(root, "volbase")
	l := &local{config: cfg, cowManager: &fakeCowVolumeManager{}}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	t.Cleanup(func() {
		if l.db != nil {
			_ = l.db.Close()
		}
	})

	volDB, err := bolt.Open(filepath.Join(root, "volumes.db"), 0600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, volDB.Close()) })

	store, err := refcount.New(volDB)
	require.NoError(t, err)
	mgr := volume.Global()
	mgr.SetRefCountStore(store)
	t.Cleanup(func() { mgr.SetRefCountStore(nil) })

	origBase := hostDirBasePath
	origList := listHostDirMounts
	origUnmount := unmountHostDir
	origLstat := lstatHostDir
	origMountPV := mountPluginVolumeBind
	origUnmountPV := unmountPluginVolumeBind
	origRunHostDir := runHostDirCommand
	origRunHostDirMountWithFD := runHostDirMountWithFD

	hostDirBasePath = filepath.Join(root, "hostdir")
	require.NoError(t, os.MkdirAll(hostDirBasePath, 0755))

	var mu sync.Mutex
	var mountCalls []recordedMountCall
	var unmountTargets []string

	listHostDirMounts = func(filter mountinfo.FilterFunc) ([]*mountinfo.Info, error) {
		return nil, nil
	}
	unmountHostDir = func(target string, flags int) error {
		mu.Lock()
		unmountTargets = append(unmountTargets, target)
		mu.Unlock()
		return nil
	}
	mountPluginVolumeBind = func(source, target, fstype string, flags uintptr, data string) error {
		mu.Lock()
		mountCalls = append(mountCalls, recordedMountCall{source: source, target: target, flags: flags})
		mu.Unlock()
		return nil
	}
	unmountPluginVolumeBind = func(target string, flags int) error {
		mu.Lock()
		unmountTargets = append(unmountTargets, target)
		mu.Unlock()
		return nil
	}

	t.Cleanup(func() {
		hostDirBasePath = origBase
		listHostDirMounts = origList
		unmountHostDir = origUnmount
		lstatHostDir = origLstat
		mountPluginVolumeBind = origMountPV
		unmountPluginVolumeBind = origUnmountPV
		runHostDirCommand = origRunHostDir
		runHostDirMountWithFD = origRunHostDirMountWithFD
	})

	return l, store, root, &mountCalls, &unmountTargets
}

func makePluginVolumeAnnotation(t *testing.T, sources []testPluginVolumeSource) map[string]string {
	t.Helper()
	raw, err := json.Marshal(sources)
	require.NoError(t, err)
	return map[string]string{"plugin-volume-sources": string(raw)}
}

func TestCreateRestartRemountsPluginVolumesAfterHostReboot(t *testing.T) {
	l, store, _, mountCalls, _ := setupRestartVolumeTestEnv(t)
	if store.BootID() == "" {
		t.Skip("host boot_id unavailable")
	}

	const (
		ns        = "ns-reboot"
		sandboxID = "sb-reboot-1"
		driver    = "test-restart-s3"
	)
	volBase := l.volumePluginBaseDir()
	rwHostPath := filepath.Join(volBase, "s3", "vol-rw")
	roHostPath := filepath.Join(volBase, "s3", "vol-ro")

	plugin := &restartTestPlugin{
		name: driver,
		attach: func(_ context.Context, req *volume.AttachRequest) (*volume.AttachResult, error) {
			hp := rwHostPath
			if req.VolumeID == "vol-ro" {
				hp = roHostPath
			}
			require.NoError(t, os.MkdirAll(hp, 0755))
			return &volume.AttachResult{
				HostPath: hp,
				Metadata: map[string]string{"mount_gen": "2"},
			}, nil
		},
	}
	volume.Global().Register(plugin)

	oldBoot := store.BootID() + "-old"
	require.NoError(t, store.Restore(ns, "vol-rw", sandboxID, driver, nil, oldBoot))
	require.NoError(t, store.Restore(ns, "vol-ro", sandboxID, driver, nil, oldBoot))

	rwBind := filepath.Join(hostDirBasePath, sandboxID, "rw", "vol-rw")
	roBind := filepath.Join(hostDirBasePath, sandboxID, "ro", "vol-ro")
	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			"vol-rw": {VolumeID: "vol-rw", Driver: driver, HostPath: "/stale/rw", BindPath: rwBind, Metadata: map[string]string{"mount_gen": "1"}},
			"vol-ro": {VolumeID: "vol-ro", Driver: driver, HostPath: roHostPath, BindPath: roBind},
		},
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"vol-rw": {VolumeName: "vol-rw", ShareDir: filepath.Dir(rwBind), BindPath: rwBind, ReadOnly: false},
			"vol-ro": {VolumeName: "vol-ro", ShareDir: filepath.Dir(roBind), BindPath: roBind, ReadOnly: true},
		},
	}))

	opts := &workflow.CreateContext{
		IsRestart: true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{
			SandboxID: sandboxID,
		},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: makePluginVolumeAnnotation(t, []testPluginVolumeSource{
				{Name: "vol-rw", Driver: driver, PrivateData: "s3://bucket/rw"},
				{Name: "vol-ro", Driver: driver, PrivateData: "s3://bucket/ro"},
			}),
		},
	}

	require.NoError(t, l.Create(ctx, opts))

	// Both volumes presented RefCount=0 across boot boundary with PrivateData preserved.
	require.Len(t, plugin.calls, 2)
	byVol := map[string]volume.AttachRequest{}
	for _, c := range plugin.calls {
		byVol[c.VolumeID] = c
	}
	require.EqualValues(t, 0, byVol["vol-rw"].RefCount)
	require.Equal(t, "s3://bucket/rw", byVol["vol-rw"].PrivateData)
	require.False(t, byVol["vol-rw"].ForceHostMount)
	require.EqualValues(t, 0, byVol["vol-ro"].RefCount)
	require.Equal(t, "s3://bucket/ro", byVol["vol-ro"].PrivateData)

	// Bind mounts: vol-ro gets MS_BIND|MS_REC + MS_BIND|MS_REMOUNT|MS_RDONLY; vol-rw gets MS_BIND|MS_REC.
	require.Equal(t, []recordedMountCall{
		{source: roHostPath, target: roBind, flags: unix.MS_BIND | unix.MS_REC},
		{source: "", target: roBind, flags: unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY},
		{source: rwHostPath, target: rwBind, flags: unix.MS_BIND | unix.MS_REC},
	}, *mountCalls)

	// Restart must not append PluginVolumeIDs (no duplicate Master +1 report)
	// and must keep refcount at 1 with updated BootID.
	require.Empty(t, opts.PluginVolumeIDs)
	for _, vid := range []string{"vol-rw", "vol-ro"} {
		rec, found, err := store.GetRecord(ns, vid)
		require.NoError(t, err)
		require.True(t, found)
		require.EqualValues(t, 1, rec.Count)
		require.Equal(t, store.BootID(), rec.BootID)
	}

	// Updated HostPath and Metadata persisted back to storage DB.
	persisted, err := l.readBackendFileInfo(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, rwHostPath, persisted.PluginVolumeBackendInfos["vol-rw"].HostPath)
	require.Equal(t, "2", persisted.PluginVolumeBackendInfos["vol-rw"].Metadata["mount_gen"])
}

func TestCreateRestartSharedNFSSubdirPluginFailAndRecover(t *testing.T) {
	l, store, _, mountCalls, _ := setupRestartVolumeTestEnv(t)

	const (
		ns        = "ns-nfs"
		sandboxID = "sb-nfs-1"
		driver    = "test-restart-nfs-subdir"
	)
	volBase := l.volumePluginBaseDir()
	// HostPath is a plain subdirectory inside a shared NFS root, NOT a mountpoint itself.
	subdirHostPath := filepath.Join(volBase, "nfs-root", "tenant-a", "vol-sub")
	bindDest := filepath.Join(hostDirBasePath, sandboxID, "rw", "vol-sub")

	backendDown := true
	plugin := &restartTestPlugin{
		name: driver,
		attach: func(_ context.Context, req *volume.AttachRequest) (*volume.AttachResult, error) {
			if backendDown {
				return nil, errors.New("nfs server unreachable")
			}
			require.NoError(t, os.MkdirAll(subdirHostPath, 0755))
			return &volume.AttachResult{HostPath: subdirHostPath}, nil
		},
	}
	volume.Global().Register(plugin)

	_, err := store.Acquire(ns, "vol-sub", sandboxID, driver)
	require.NoError(t, err)

	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			"vol-sub": {VolumeID: "vol-sub", Driver: driver, HostPath: subdirHostPath, BindPath: bindDest},
		},
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"vol-sub": {VolumeName: "vol-sub", ShareDir: filepath.Dir(bindDest), BindPath: bindDest},
		},
	}))

	opts := &workflow.CreateContext{
		IsRestart:        true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: makePluginVolumeAnnotation(t, []testPluginVolumeSource{
				{Name: "vol-sub", Driver: driver, PrivateData: "tenant-a/vol-sub"},
			}),
		},
	}

	// Backend unavailable: must fail with CreateStorageFailed, do no bind, and keep holder.
	err = l.Create(ctx, opts)
	require.Error(t, err)
	st, ok := ret.FromError(err)
	require.True(t, ok)
	require.Equal(t, errorcode.ErrorCode_CreateStorageFailed, st.Code())
	require.Empty(t, *mountCalls)

	rec, found, err := store.GetRecord(ns, "vol-sub")
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 1, rec.Count)
	require.Contains(t, rec.SandboxIDs, sandboxID)

	// Backend recovers: retry succeeds and binds subdirHostPath.
	backendDown = false
	require.NoError(t, l.Create(ctx, opts))
	require.Len(t, *mountCalls, 1)
	require.Equal(t, subdirHostPath, (*mountCalls)[0].source)
	require.Equal(t, bindDest, (*mountCalls)[0].target)
}

func TestCreateRestartSameBootDetachesStaleBindsAndForcesOnlyDeadFuse(t *testing.T) {
	l, store, _, mountCalls, unmountTargets := setupRestartVolumeTestEnv(t)

	const (
		ns        = "ns-same-boot"
		sandboxID = "sb-k8s-1"
		s3Driver  = "test-restart-fuse-s3"
		nfsDriver = "test-restart-plain-nfs"
	)
	volBase := l.volumePluginBaseDir()
	s3Host := filepath.Join(volBase, "s3", "vol-fuse")
	nfsHost := filepath.Join(volBase, "nfs", "vol-nfs")
	require.NoError(t, os.MkdirAll(s3Host, 0755))
	require.NoError(t, os.MkdirAll(nfsHost, 0755))

	s3Bind := filepath.Join(hostDirBasePath, sandboxID, "rw", "vol-fuse")
	nfsBind := filepath.Join(hostDirBasePath, sandboxID, "rw", "vol-nfs")
	require.NoError(t, os.MkdirAll(s3Bind, 0755))
	require.NoError(t, os.MkdirAll(nfsBind, 0755))

	resolvedBase, err := filepath.EvalSymlinks(hostDirBasePath)
	require.NoError(t, err)
	resolvedS3Bind := filepath.Join(resolvedBase, sandboxID, "rw", "vol-fuse")
	resolvedNFSBind := filepath.Join(resolvedBase, sandboxID, "rw", "vol-nfs")

	activeMounts := []*mountinfo.Info{
		{Mountpoint: resolvedS3Bind, FSType: "fuse.s3fs"},
		{Mountpoint: resolvedNFSBind, FSType: "nfs4"},
	}
	listHostDirMounts = func(filter mountinfo.FilterFunc) ([]*mountinfo.Info, error) {
		var out []*mountinfo.Info
		for _, m := range activeMounts {
			if filter != nil {
				skip, stop := filter(m)
				if skip {
					continue
				}
				if stop {
					break
				}
			}
			out = append(out, m)
		}
		return out, nil
	}
	baseUnmount := unmountHostDir
	unmountHostDir = func(target string, flags int) error {
		for i, m := range activeMounts {
			if m.Mountpoint == target {
				activeMounts = append(activeMounts[:i], activeMounts[i+1:]...)
				return baseUnmount(target, flags)
			}
		}
		return unix.EINVAL
	}

	var statted []string
	lstatHostDir = func(path string) (os.FileInfo, error) {
		statted = append(statted, path)
		if path == resolvedS3Bind {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: syscall.ENOTCONN}
		}
		return os.Lstat(path)
	}

	s3Plugin := &restartTestPlugin{
		name: s3Driver,
		attach: func(_ context.Context, _ *volume.AttachRequest) (*volume.AttachResult, error) {
			return &volume.AttachResult{HostPath: s3Host}, nil
		},
	}
	nfsPlugin := &restartTestPlugin{
		name: nfsDriver,
		attach: func(_ context.Context, _ *volume.AttachRequest) (*volume.AttachResult, error) {
			return &volume.AttachResult{HostPath: nfsHost}, nil
		},
	}
	volume.Global().Register(s3Plugin)
	volume.Global().Register(nfsPlugin)

	// Same-boot holders already present in refcount.Store.
	_, err = store.Acquire(ns, "vol-fuse", sandboxID, s3Driver)
	require.NoError(t, err)
	_, err = store.Acquire(ns, "vol-nfs", sandboxID, nfsDriver)
	require.NoError(t, err)

	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			"vol-fuse": {VolumeID: "vol-fuse", Driver: s3Driver, HostPath: s3Host, BindPath: s3Bind},
			"vol-nfs":  {VolumeID: "vol-nfs", Driver: nfsDriver, HostPath: nfsHost, BindPath: nfsBind},
		},
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"vol-fuse": {VolumeName: "vol-fuse", ShareDir: filepath.Dir(s3Bind), BindPath: s3Bind},
			"vol-nfs":  {VolumeName: "vol-nfs", ShareDir: filepath.Dir(nfsBind), BindPath: nfsBind},
		},
	}))

	opts := &workflow.CreateContext{
		IsRestart:        true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo:          &cubebox.RunCubeSandboxRequest{},
	}
	require.NoError(t, l.Create(ctx, opts))

	// Only FUSE mount was statted; hard-NFS mount was NEVER statted.
	require.Equal(t, []string{resolvedS3Bind}, statted)

	// Both old binds were detached before rebinding (prevents stacked mounts).
	require.ElementsMatch(t, []string{resolvedS3Bind, resolvedNFSBind}, *unmountTargets)

	// Dead FUSE mount received ForceHostMount -> RefCount=0; healthy NFS received RefCount=1.
	require.Len(t, s3Plugin.calls, 1)
	require.True(t, s3Plugin.calls[0].ForceHostMount)
	require.EqualValues(t, 0, s3Plugin.calls[0].RefCount)

	require.Len(t, nfsPlugin.calls, 1)
	require.False(t, nfsPlugin.calls[0].ForceHostMount)
	require.EqualValues(t, 1, nfsPlugin.calls[0].RefCount)

	// Clean single-layer binds re-established.
	require.Len(t, *mountCalls, 2)
}

func TestCreateRestartConcurrentSharedVolumeAfterReboot(t *testing.T) {
	l, store, _, _, _ := setupRestartVolumeTestEnv(t)
	if store.BootID() == "" {
		t.Skip("host boot_id unavailable")
	}

	const (
		ns     = "ns-shared"
		driver = "test-restart-concurrent"
	)
	hostPath := filepath.Join(l.volumePluginBaseDir(), "shared", "vol-shared")
	require.NoError(t, os.MkdirAll(hostPath, 0755))

	plugin := &restartTestPlugin{
		name: driver,
		attach: func(_ context.Context, _ *volume.AttachRequest) (*volume.AttachResult, error) {
			return &volume.AttachResult{HostPath: hostPath}, nil
		},
	}
	volume.Global().Register(plugin)

	oldBoot := store.BootID() + "-prev"
	ctx := namespaces.WithNamespace(t.Context(), ns)
	for _, sb := range []string{"sb-shared-1", "sb-shared-2"} {
		require.NoError(t, store.Restore(ns, "vol-shared", sb, driver, nil, oldBoot))
		bind := filepath.Join(hostDirBasePath, sb, "rw", "vol-shared")
		require.NoError(t, l.writeBackendFileInfo(ctx, sb, &StorageInfo{
			SandboxID: sb,
			Namespace: ns,
			PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
				"vol-shared": {VolumeID: "vol-shared", Driver: driver, HostPath: hostPath, BindPath: bind},
			},
			HostDirBackendInfos: map[string]*HostDirBackendInfo{
				"vol-shared": {VolumeName: "vol-shared", ShareDir: filepath.Dir(bind), BindPath: bind},
			},
		}))
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, sb := range []string{"sb-shared-1", "sb-shared-2"} {
		wg.Add(1)
		go func(idx int, sandboxID string) {
			defer wg.Done()
			errs[idx] = l.Create(ctx, &workflow.CreateContext{
				IsRestart:        true,
				BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
				ReqInfo:          &cubebox.RunCubeSandboxRequest{},
			})
		}(i, sb)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	require.Len(t, plugin.calls, 2)
	require.ElementsMatch(t, []int64{0, 2}, []int64{plugin.calls[0].RefCount, plugin.calls[1].RefCount})

	rec, found, err := store.GetRecord(ns, "vol-shared")
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 2, rec.Count)
	require.Equal(t, store.BootID(), rec.BootID)
}

func TestCreateRestartHotplugPluginVolumeRecoveredWithoutReqInfoEntry(t *testing.T) {
	l, store, _, mountCalls, _ := setupRestartVolumeTestEnv(t)

	const (
		ns        = "ns-hotplug"
		sandboxID = "sb-hotplug-1"
		driver    = "test-restart-hotplug"
	)
	hostPath := filepath.Join(l.volumePluginBaseDir(), "hotplug", "vol-hp")
	require.NoError(t, os.MkdirAll(hostPath, 0755))
	bindDest := filepath.Join(hostDirBasePath, sandboxID, "rw", "vol-hp")

	plugin := &restartTestPlugin{
		name: driver,
		attach: func(_ context.Context, _ *volume.AttachRequest) (*volume.AttachResult, error) {
			return &volume.AttachResult{HostPath: hostPath}, nil
		},
	}
	volume.Global().Register(plugin)
	_, err := store.Acquire(ns, "vol-hp", sandboxID, driver)
	require.NoError(t, err)

	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			"vol-hp": {VolumeID: "vol-hp", Driver: driver, HostPath: hostPath, BindPath: bindDest},
		},
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"vol-hp": {VolumeName: "vol-hp", ShareDir: filepath.Dir(bindDest), BindPath: bindDest},
		},
	}))

	// ReqInfo has NO entry for vol-hp (added via hotplug after initial Create).
	opts := &workflow.CreateContext{
		IsRestart:        true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo:          &cubebox.RunCubeSandboxRequest{},
	}
	require.NoError(t, l.Create(ctx, opts))
	require.Len(t, plugin.calls, 1)
	require.Equal(t, "vol-hp", plugin.calls[0].VolumeID)
	require.Len(t, *mountCalls, 1)
	require.Equal(t, bindDest, (*mountCalls)[0].target)
}

func TestCreateRestartRebindsHostDirVolumesAndCleansUpFailedRORemount(t *testing.T) {
	l, _, root, _, unmountTargets := setupRestartVolumeTestEnv(t)

	const (
		ns        = "ns-hostdir"
		sandboxID = "sb-hd-1"
	)
	hostRW := filepath.Join(root, "src-rw")
	hostRO := filepath.Join(root, "src-ro")
	require.NoError(t, os.MkdirAll(hostRW, 0755))
	require.NoError(t, os.MkdirAll(hostRO, 0755))

	bindRW := filepath.Join(hostDirBasePath, sandboxID, "rw", "data-rw")
	bindRO := filepath.Join(hostDirBasePath, sandboxID, "ro", "data-ro")

	var cmds [][]string
	runHostDirCommand = func(_ context.Context, name string, args ...string) error {
		cmds = append(cmds, append([]string{name}, args...))
		return nil
	}
	runHostDirMountWithFD = func(_ context.Context, name string, srcFile *os.File, args ...string) error {
		cmds = append(cmds, append([]string{name, "src=" + srcFile.Name()}, args...))
		return nil
	}

	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"hd-rw/data-rw": {VolumeName: "hd-rw", ShareDir: filepath.Dir(bindRW), BindPath: bindRW, ReadOnly: false},
			"hd-ro/data-ro": {VolumeName: "hd-ro", ShareDir: filepath.Dir(bindRO), BindPath: bindRO, ReadOnly: true},
		},
	}))

	opts := &workflow.CreateContext{
		IsRestart:        true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Volumes: []*cubebox.Volume{
				{
					Name: "hd-rw",
					VolumeSource: &cubebox.VolumeSource{
						HostDirVolumes: &cubebox.HostDirVolumeSources{
							VolumeSources: []*cubebox.HostDirSource{{Name: "data-rw", HostPath: hostRW}},
						},
					},
				},
				{
					Name: "hd-ro",
					VolumeSource: &cubebox.VolumeSource{
						HostDirVolumes: &cubebox.HostDirVolumeSources{
							VolumeSources: []*cubebox.HostDirSource{{Name: "data-ro", HostPath: hostRO}},
						},
					},
				},
			},
		},
	}

	require.NoError(t, l.Create(ctx, opts))
	require.Equal(t, [][]string{
		{hostDirMountBinary, "src=" + hostRW, "--no-canonicalize", "--rbind", hostDirMountFDSource, bindRW},
		{hostDirMountBinary, "src=" + hostRO, "--no-canonicalize", "--rbind", hostDirMountFDSource, bindRO},
		{hostDirMountBinary, "-o", "remount,bind,ro", bindRO},
	}, cmds)

	// Verify failed RO remount cleans up the half-built RW bind.
	*unmountTargets = nil
	runHostDirMountWithFD = func(_ context.Context, _ string, _ *os.File, _ ...string) error {
		return nil
	}
	runHostDirCommand = func(_ context.Context, _ string, _ ...string) error {
		return errors.New("ro remount failed")
	}
	srcRO, err := os.Open(hostRO)
	require.NoError(t, err)
	defer srcRO.Close()
	err = bindHostDir(ctx, srcRO, bindRO, true)
	require.Error(t, err)
	require.Equal(t, []string{bindRO}, *unmountTargets)
}

func TestCreateRestartRejectsSymlinkedHostDirSource(t *testing.T) {
	l, _, root, _, _ := setupRestartVolumeTestEnv(t)

	const (
		ns        = "ns-hostdir-link"
		sandboxID = "sb-hd-link"
	)
	hostPath := filepath.Join(root, "src-link")
	require.NoError(t, os.Symlink("/", hostPath))
	bindDest := filepath.Join(hostDirBasePath, sandboxID, "rw", "data")

	mounted := false
	runHostDirMountWithFD = func(_ context.Context, _ string, _ *os.File, _ ...string) error {
		mounted = true
		return nil
	}

	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"hd/data": {VolumeName: "hd", ShareDir: filepath.Dir(bindDest), BindPath: bindDest},
		},
	}))

	opts := &workflow.CreateContext{
		IsRestart:        true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Volumes: []*cubebox.Volume{{
				Name: "hd",
				VolumeSource: &cubebox.VolumeSource{
					HostDirVolumes: &cubebox.HostDirVolumeSources{
						VolumeSources: []*cubebox.HostDirSource{{Name: "data", HostPath: hostPath}},
					},
				},
			}},
		},
	}

	err := l.Create(ctx, opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "without symlinks")
	require.False(t, mounted)
}

func TestRestartPluginVolumeRORemountFailureCleansUpRWBind(t *testing.T) {
	l, store, _, _, unmountTargets := setupRestartVolumeTestEnv(t)

	const (
		ns        = "ns-ro-fail"
		sandboxID = "sb-ro-fail"
		driver    = "test-restart-ro-fail"
	)
	hostPath := filepath.Join(l.volumePluginBaseDir(), "ro", "vol-ro")
	require.NoError(t, os.MkdirAll(hostPath, 0755))
	bindDest := filepath.Join(hostDirBasePath, sandboxID, "ro", "vol-ro")

	plugin := &restartTestPlugin{
		name: driver,
		attach: func(_ context.Context, _ *volume.AttachRequest) (*volume.AttachResult, error) {
			return &volume.AttachResult{HostPath: hostPath}, nil
		},
	}
	volume.Global().Register(plugin)
	_, err := store.Acquire(ns, "vol-ro", sandboxID, driver)
	require.NoError(t, err)

	mountPluginVolumeBind = func(_, _ string, _ string, flags uintptr, _ string) error {
		if flags&unix.MS_REMOUNT != 0 {
			return errors.New("remount ro denied")
		}
		return nil
	}

	ctx := namespaces.WithNamespace(t.Context(), ns)
	require.NoError(t, l.writeBackendFileInfo(ctx, sandboxID, &StorageInfo{
		SandboxID: sandboxID,
		Namespace: ns,
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			"vol-ro": {VolumeID: "vol-ro", Driver: driver, HostPath: hostPath, BindPath: bindDest},
		},
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"vol-ro": {VolumeName: "vol-ro", ShareDir: filepath.Dir(bindDest), BindPath: bindDest, ReadOnly: true},
		},
	}))

	err = l.Create(ctx, &workflow.CreateContext{
		IsRestart:        true,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo:          &cubebox.RunCubeSandboxRequest{},
	})
	require.Error(t, err)
	require.Equal(t, []string{bindDest}, *unmountTargets)
}
