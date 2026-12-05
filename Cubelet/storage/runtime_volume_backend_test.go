// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
	"golang.org/x/sys/unix"
)

const (
	runtimeBackendSandboxID = "running-sandbox"
	runtimeBackendNamespace = "runtime-backend-test"
	runtimeBackendOldVolume = "work"
	runtimeBackendNewVolume = "dataset"
)

type runtimeBackendTestPlugin struct {
	volume.VolumePlugin
	name       string
	attached   []string
	lastAttach volume.AttachRequest
	results    map[string]*volume.AttachResult
	detached   []volume.DetachRequest
	hostPath   string
	attachErr  error
	detachErr  error
	onAttach   func()
	onDetach   func(context.Context)
}

func (p *runtimeBackendTestPlugin) Name() string { return p.name }

func (*runtimeBackendTestPlugin) Init(context.Context, volume.PluginConfig) error { return nil }

func (*runtimeBackendTestPlugin) Close() error { return nil }

func (p *runtimeBackendTestPlugin) Attach(_ context.Context, req *volume.AttachRequest) (*volume.AttachResult, error) {
	p.attached = append(p.attached, req.VolumeID)
	p.lastAttach = *req
	if p.attachErr != nil {
		return nil, p.attachErr
	}
	hostPath := filepath.Join(req.VolumeBaseDir, req.VolumeID)
	if err := os.MkdirAll(hostPath, 0700); err != nil {
		return nil, err
	}
	if p.hostPath != "" {
		hostPath = p.hostPath
	}
	result := &volume.AttachResult{
		VolumeID: req.VolumeID,
		HostPath: hostPath,
		Metadata: map[string]string{
			"cleanup-token": uuid.NewString(),
			"source":        "opaque/source:" + req.VolumeID,
		},
	}
	p.results[req.VolumeID] = result
	if p.onAttach != nil {
		p.onAttach()
	}
	return result, nil
}

func (p *runtimeBackendTestPlugin) Detach(ctx context.Context, req *volume.DetachRequest) error {
	p.detached = append(p.detached, *req)
	if p.onDetach != nil {
		p.onDetach(ctx)
	}
	return p.detachErr
}

type runtimeBackendFixture struct {
	root       string
	storage    *local
	holderDB   *bolt.DB
	holders    *refcount.Store
	driver     *runtimeBackendTestPlugin
	initial    *StorageInfo
	mounts     [][]string
	unmounts   []string
	bindErr    error
	remountErr error
	unmountErr error
}

func newRuntimeBackendFixture(t *testing.T) *runtimeBackendFixture {
	t.Helper()
	f := &runtimeBackendFixture{
		root: t.TempDir(),
		driver: &runtimeBackendTestPlugin{
			name:    "test-runtime-backend-" + uuid.NewString(),
			results: make(map[string]*volume.AttachResult),
		},
	}
	previousHostDirBasePath := hostDirBasePath
	previousRunCommand, previousUnmount := runHostDirCommand, unmountHostDir
	hostDirBasePath = filepath.Join(f.root, "hostdir")
	runHostDirCommand = func(_ context.Context, name string, args ...string) error {
		f.mounts = append(f.mounts, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "--rbind" {
			return f.bindErr
		}
		return f.remountErr
	}
	unmountHostDir = func(target string, flags int) error {
		require.Equal(t, unix.MNT_DETACH, flags)
		f.unmounts = append(f.unmounts, target)
		return f.unmountErr
	}
	manager := volume.Global()
	previousStore := manager.RefCountStore()
	manager.Register(f.driver)
	t.Cleanup(func() {
		hostDirBasePath = previousHostDirBasePath
		runHostDirCommand, unmountHostDir = previousRunCommand, previousUnmount
		manager.SetRefCountStore(previousStore)
		if f.holderDB != nil {
			require.NoError(t, f.holderDB.Close())
		}
		if f.storage != nil {
			require.NoError(t, f.storage.db.Close())
		}
	})
	f.reopenStorage(t, &bolt.Options{})
	f.reopenHolders(t)
	require.NoError(t, os.MkdirAll(f.storage.failoverDir(), 0700))

	oldResult, err := manager.Attach(t.Context(), f.request(runtimeBackendOldVolume))
	require.NoError(t, err)
	f.initial = &StorageInfo{
		SandboxID:    runtimeBackendSandboxID,
		Namespace:    runtimeBackendNamespace,
		InstanceType: "test-instance",
		CreateAt:     time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC),
		UpdateAt:     time.Date(2026, 11, 21, 1, 0, 0, 0, time.UTC),
		TemplateID:   "test-template",
		Volumes:      map[string]*BackendFileInfo{"root": {Name: "root", FilePath: filepath.Join(f.root, "disk"), SizeLimit: 5}},
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			runtimeBackendOldVolume: {
				VolumeName: runtimeBackendOldVolume,
				ShareDir:   filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw"),
				BindPath:   filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw", runtimeBackendOldVolume),
			},
		},
		PluginVolumeBackendInfos: map[string]*PluginVolumeBackendInfo{
			runtimeBackendOldVolume: {
				VolumeID: runtimeBackendOldVolume,
				Driver:   f.driver.Name(),
				HostPath: oldResult.HostPath,
				Metadata: oldResult.Metadata,
			},
		},
	}
	require.NoError(t, f.storage.writeBackendFileInfo(t.Context(), runtimeBackendSandboxID, f.initial))
	return f
}

func (f *runtimeBackendFixture) request(id string) *volume.AttachRequest {
	return &volume.AttachRequest{
		SandboxID:     runtimeBackendSandboxID,
		Namespace:     runtimeBackendNamespace,
		VolumeID:      id,
		Driver:        f.driver.Name(),
		VolumeBaseDir: f.storage.volumePluginBaseDir(),
	}
}

func (f *runtimeBackendFixture) readInfo(t *testing.T) *StorageInfo {
	t.Helper()
	info, err := f.storage.readBackendFileInfo(t.Context(), runtimeBackendSandboxID)
	require.NoError(t, err)
	return info
}

func (f *runtimeBackendFixture) requireHolder(t *testing.T, id string, held bool) refcount.RefCountRecord {
	t.Helper()
	record, found, err := f.holders.GetRecord(runtimeBackendNamespace, id)
	require.NoError(t, err)
	require.Equal(t, held, found)
	return record
}

func (f *runtimeBackendFixture) requireNoSideEffects(t *testing.T) {
	t.Helper()
	require.Equal(t, []string{runtimeBackendOldVolume}, f.driver.attached)
	require.Empty(t, f.driver.detached)
	require.Empty(t, f.mounts)
	require.Empty(t, f.unmounts)
}

func (f *runtimeBackendFixture) reopenStorage(t *testing.T, options *bolt.Options) {
	t.Helper()
	if f.storage != nil {
		require.NoError(t, f.storage.db.Close())
		f.storage = nil
	}
	db, err := utils.NewCubeStore(filepath.Join(f.root, "storage.db"), options)
	require.NoError(t, err)
	f.storage = &local{
		db: db,
		config: &Config{
			RootPath:            f.root,
			VolumePluginBaseDir: filepath.Join(f.root, "plugin-backends"),
		},
	}
}

func (f *runtimeBackendFixture) reopenHolders(t *testing.T) {
	t.Helper()
	manager := volume.Global()
	if f.holderDB != nil {
		manager.SetRefCountStore(nil)
		require.NoError(t, f.holderDB.Close())
		f.holderDB = nil
	}
	db, err := bolt.Open(filepath.Join(f.root, "holders.db"), 0600, &bolt.Options{})
	require.NoError(t, err)
	f.holderDB = db
	f.holders, err = refcount.New(db)
	require.NoError(t, err)
	manager.SetRefCountStore(f.holders)
}

func (f *runtimeBackendFixture) requireMergedInfo(t *testing.T, info *StorageInfo) {
	t.Helper()
	result := f.driver.results[runtimeBackendNewVolume]
	require.NotNil(t, result)
	expected := *f.initial
	expected.PluginVolumeBackendInfos = map[string]*PluginVolumeBackendInfo{
		runtimeBackendOldVolume: f.initial.PluginVolumeBackendInfos[runtimeBackendOldVolume],
		runtimeBackendNewVolume: {
			VolumeID: runtimeBackendNewVolume,
			Driver:   f.driver.Name(),
			HostPath: result.HostPath,
			BindPath: filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw", runtimeBackendNewVolume),
			Metadata: result.Metadata,
		},
	}
	expected.HostDirBackendInfos = map[string]*HostDirBackendInfo{
		runtimeBackendOldVolume: f.initial.HostDirBackendInfos[runtimeBackendOldVolume],
		runtimeBackendNewVolume: {
			VolumeName: runtimeBackendNewVolume,
			ShareDir:   filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw"),
			BindPath:   filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw", runtimeBackendNewVolume),
		},
	}
	require.Equal(t, &expected, info)
}

func TestRuntimeVolumeBackendRestartInputs(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readonly=%v", readOnly), func(t *testing.T) {
			f := newRuntimeBackendFixture(t)
			backend, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), readOnly, nil)
			require.NoError(t, err)
			mode := "rw"
			if readOnly {
				mode = "ro"
			}
			shareDir := filepath.Join(hostDirBasePath, runtimeBackendSandboxID, mode)
			require.Equal(t, filepath.Join(shareDir, runtimeBackendNewVolume), backend.BindPath)
			require.NotEqual(t, backend.HostPath, backend.BindPath)
			wantMounts := [][]string{{hostDirMountBinary, "--rbind", backend.HostPath, backend.BindPath}}
			if readOnly {
				wantMounts = append(wantMounts, []string{hostDirMountBinary, "-o", "remount,bind,ro", backend.BindPath})
			}
			require.Equal(t, wantMounts, f.mounts)
			f.reopenStorage(t, &bolt.Options{})
			opts := &workflow.CreateContext{
				IsRestart:        true,
				BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: runtimeBackendSandboxID},
			}
			require.NoError(t, f.storage.Create(t.Context(), opts))
			info, ok := opts.StorageInfo.(*StorageInfo)
			require.True(t, ok)
			plan, err := info.PlanHostDirMounts(t.Context(), []*cubebox.VolumeMounts{{
				Name: runtimeBackendNewVolume, ContainerPath: "/data", Readonly: readOnly,
			}})
			require.NoError(t, err)
			require.Equal(t, []HostDirMount{{
				VolumeName: runtimeBackendNewVolume, SourceSubdir: runtimeBackendNewVolume,
				ContainerPath: "/data", ReadOnly: readOnly,
			}}, plan)
			require.Equal(t, backend.BindPath, info.HostDirBackendInfos[runtimeBackendNewVolume].BindPath)
			require.Equal(t, shareDir, info.HostDirBackendInfos[runtimeBackendNewVolume].ShareDir)
			if !readOnly {
				require.Equal(t, info.HostDirBackendInfos[runtimeBackendOldVolume].ShareDir, shareDir,
					"RW volumes must reuse the same legacy virtio_rw channel root")
			}
			require.Equal(t, []string{runtimeBackendOldVolume, runtimeBackendNewVolume}, f.driver.attached,
				"restart must reuse the prepared backend without another plugin attach")
		})
	}
}

func TestRuntimeVolumeBackendStorage(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("returns readable metadata with shared holder=%v", shared), func(t *testing.T) {
			f := newRuntimeBackendFixture(t)
			const firstHolder = "first-holder"
			wantReports := []string{runtimeBackendNewVolume}
			wantCount := int64(1)
			wantAttaches := []string{runtimeBackendOldVolume, runtimeBackendNewVolume}
			if shared {
				first := f.request(runtimeBackendNewVolume)
				first.SandboxID = firstHolder
				_, err := volume.Global().Attach(t.Context(), first)
				require.NoError(t, err)
				reports, err := volume.Global().TakeCreateReports(runtimeBackendNamespace, firstHolder, []string{runtimeBackendNewVolume})
				require.NoError(t, err)
				require.Equal(t, wantReports, reports)
				wantReports = nil
				wantCount++
				wantAttaches = append(wantAttaches, runtimeBackendNewVolume)
			}
			req := f.request(runtimeBackendNewVolume)
			req.PrivateData = "opaque:resolved-volume-row"
			_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *req, false, nil)
			require.NoError(t, err)
			f.requireMergedInfo(t, f.readInfo(t))
			require.Equal(t, wantAttaches, f.driver.attached)
			require.Equal(t, req.Driver, f.driver.lastAttach.Driver)
			require.Equal(t, req.PrivateData, f.driver.lastAttach.PrivateData)
			require.Equal(t, wantCount-1, f.driver.lastAttach.RefCount)

			reports, err := volume.Global().TakeCreateReports(runtimeBackendNamespace, runtimeBackendSandboxID, []string{runtimeBackendNewVolume})
			require.NoError(t, err)
			require.Equal(t, wantReports, reports)
			f.reopenHolders(t)
			record := f.requireHolder(t, runtimeBackendNewVolume, true)
			require.Equal(t, wantCount, record.Count)
			require.Contains(t, record.SandboxIDs, runtimeBackendSandboxID)
			if shared {
				require.Contains(t, record.SandboxIDs, firstHolder)
			}
			require.NotNil(t, record.ReportPending)
			require.False(t, *record.ReportPending)
			reports, err = volume.Global().TakeCreateReports(runtimeBackendNamespace, runtimeBackendSandboxID, []string{runtimeBackendNewVolume})
			require.NoError(t, err)
			require.Empty(t, reports, "reopening the holder store must not report another node reference")
		})
	}

	t.Run("fallback write leaves the old record visible", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			detachErr  error
			unmountErr error
		}{
			{name: "successful cleanup"},
			{name: "unknown cleanup", detachErr: errors.New("backend detach failed")},
			{name: "bind cleanup failed", unmountErr: unix.EBUSY},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRuntimeBackendFixture(t)
				f.reopenStorage(t, &bolt.Options{ReadOnly: true})
				fallback := filepath.Join(f.storage.failoverDir(), runtimeBackendSandboxID)
				require.NoFileExists(t, fallback)
				oldBytes, err := f.storage.db.Get(bucketName, runtimeBackendSandboxID)
				require.NoError(t, err)
				require.ErrorIs(t, f.storage.db.Set(bucketName, runtimeBackendSandboxID, oldBytes), bolterrors.ErrDatabaseReadOnly)

				f.driver.detachErr = tc.detachErr
				f.unmountErr = tc.unmountErr
				f.driver.onDetach = func(ctx context.Context) {
					require.NoError(t, ctx.Err())
					require.Equal(t, []string{filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw", runtimeBackendNewVolume)}, f.unmounts)
					backupBytes, err := os.ReadFile(fallback)
					require.NoError(t, err)
					var backup StorageInfo
					require.NoError(t, json.Unmarshal(backupBytes, &backup))
					f.requireMergedInfo(t, &backup)
				}
				_, err = f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
				require.ErrorContains(t, err, "storage read-back did not confirm plugin volume \"dataset\"")
				require.Equal(t, []string{runtimeBackendOldVolume, runtimeBackendNewVolume}, f.driver.attached)
				if tc.unmountErr == nil {
					require.Equal(t, []volume.DetachRequest{{
						SandboxID: runtimeBackendSandboxID, Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendNewVolume,
						Driver: f.driver.Name(), Metadata: f.driver.results[runtimeBackendNewVolume].Metadata, RequireRecordedHolder: true,
					}}, f.driver.detached)
				} else {
					require.ErrorIs(t, err, tc.unmountErr)
					require.Empty(t, f.driver.detached, "do not detach while the sandbox bind may still be mounted")
				}

				require.Equal(t, f.initial, f.readInfo(t))
				scanned, err := f.storage.readAllFileInfo()
				require.NoError(t, err)
				holders, err := f.holders.ListForSandbox(runtimeBackendSandboxID)
				require.NoError(t, err)
				newHolder := refcount.SandboxRecord{Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendNewVolume, RefCount: 1}
				if tc.detachErr == nil && tc.unmountErr == nil {
					require.NoFileExists(t, fallback)
					require.Equal(t, oldBytes, scanned[runtimeBackendSandboxID])
					require.NotContains(t, holders, newHolder)
				} else {
					require.FileExists(t, fallback)
					var backup StorageInfo
					require.NoError(t, json.Unmarshal(scanned[runtimeBackendSandboxID], &backup))
					f.requireMergedInfo(t, &backup)
					require.Contains(t, holders, newHolder)
				}
			})
		}
	})

	t.Run("destroy preserves conflicting plugin cleanup records after reopen", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		rootFile := f.initial.Volumes["root"].FilePath
		require.NoError(t, os.WriteFile(rootFile, []byte("live rootfs"), 0600))
		f.reopenStorage(t, &bolt.Options{ReadOnly: true})
		f.driver.detachErr = errors.New("backend detach failed")
		_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorContains(t, err, "backend detach failed")

		f.reopenStorage(t, &bolt.Options{})
		f.reopenHolders(t)
		f.driver.detachErr = nil
		f.driver.detached = nil
		fallback := filepath.Join(f.storage.failoverDir(), runtimeBackendSandboxID)
		oldBolt, err := f.storage.db.Get(bucketName, runtimeBackendSandboxID)
		require.NoError(t, err)
		oldFallback, err := os.ReadFile(fallback)
		require.NoError(t, err)
		holders, err := f.holders.ListForSandbox(runtimeBackendSandboxID)
		require.NoError(t, err)
		require.Len(t, holders, 2)

		err = f.storage.Destroy(t.Context(), &workflow.DestroyContext{
			BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: runtimeBackendSandboxID},
		})
		require.ErrorContains(t, err, "storage fallback contains plugin volume")
		rerr, _ := ret.FromError(err)
		require.Equal(t, errorcode.ErrorCode_DestroyStorageFailed, rerr.Code())
		require.Empty(t, f.driver.detached)
		require.FileExists(t, rootFile)
		gotBolt, err := f.storage.db.Get(bucketName, runtimeBackendSandboxID)
		require.NoError(t, err)
		require.Equal(t, oldBolt, gotBolt)
		gotFallback, err := os.ReadFile(fallback)
		require.NoError(t, err)
		require.Equal(t, oldFallback, gotFallback)
		gotHolders, err := f.holders.ListForSandbox(runtimeBackendSandboxID)
		require.NoError(t, err)
		require.ElementsMatch(t, holders, gotHolders)
	})

	t.Run("destroy uses newer Bolt cleanup metadata for the same volume", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		oldBolt, err := f.storage.db.Get(bucketName, runtimeBackendSandboxID)
		require.NoError(t, err)
		fallback := filepath.Join(f.storage.failoverDir(), runtimeBackendSandboxID)
		require.NoError(t, os.WriteFile(fallback, oldBolt, 0600))
		metadata := map[string]string{"cleanup-token": "updated"}
		f.initial.PluginVolumeBackendInfos[runtimeBackendOldVolume].Metadata = metadata
		require.NoError(t, f.storage.writeBackendFileInfo(t.Context(), runtimeBackendSandboxID, f.initial))

		require.NoError(t, f.storage.Destroy(t.Context(), &workflow.DestroyContext{
			BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: runtimeBackendSandboxID},
		}))
		require.Len(t, f.driver.detached, 1)
		require.Equal(t, runtimeBackendOldVolume, f.driver.detached[0].VolumeID)
		require.Equal(t, f.driver.Name(), f.driver.detached[0].Driver)
		require.Equal(t, metadata, f.driver.detached[0].Metadata)
	})

	t.Run("destroy uses the persisted original metadata after reopen", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.NoError(t, err)
		f.reopenStorage(t, &bolt.Options{})
		f.reopenHolders(t)
		holders, err := f.holders.ListForSandbox(runtimeBackendSandboxID)
		require.NoError(t, err)
		require.ElementsMatch(t, []refcount.SandboxRecord{
			{Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendOldVolume, RefCount: 1},
			{Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendNewVolume, RefCount: 1},
		}, holders)

		require.NoError(t, f.storage.Destroy(t.Context(), &workflow.DestroyContext{
			BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: runtimeBackendSandboxID},
		}))
		require.ElementsMatch(t, []volume.DetachRequest{
			{SandboxID: runtimeBackendSandboxID, Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendOldVolume,
				Driver: f.driver.Name(), Metadata: f.driver.results[runtimeBackendOldVolume].Metadata},
			{SandboxID: runtimeBackendSandboxID, Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendNewVolume,
				Driver: f.driver.Name(), Metadata: f.driver.results[runtimeBackendNewVolume].Metadata},
		}, f.driver.detached)
		require.Equal(t, []string{runtimeBackendOldVolume, runtimeBackendNewVolume}, f.driver.attached)
		holders, err = f.holders.ListForSandbox(runtimeBackendSandboxID)
		require.NoError(t, err)
		require.Empty(t, holders)
		for _, id := range []string{runtimeBackendOldVolume, runtimeBackendNewVolume} {
			count, err := f.holders.Get(runtimeBackendNamespace, id)
			require.NoError(t, err)
			require.Zero(t, count)
		}
		_, err = f.storage.readBackendFileInfoRaw(t.Context(), runtimeBackendSandboxID)
		require.ErrorIs(t, err, utils.ErrorKeyNotFound)
	})
}

func TestRuntimeVolumeBackendNotStarted(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *runtimeBackendFixture) (*PluginVolumeBackendInfo, error)
	}{
		{"storage unavailable", func(t *testing.T, f *runtimeBackendFixture) (*PluginVolumeBackendInfo, error) {
			previous := localStorage
			localStorage = nil
			defer func() { localStorage = previous }()
			return PrepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		}},
		{"database unavailable", func(t *testing.T, f *runtimeBackendFixture) (*PluginVolumeBackendInfo, error) {
			previous := localStorage
			localStorage = &local{}
			defer func() { localStorage = previous }()
			return PrepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		}},
		{"invalid sandbox ID", func(t *testing.T, f *runtimeBackendFixture) (*PluginVolumeBackendInfo, error) {
			req := f.request(runtimeBackendNewVolume)
			req.SandboxID = "../escape"
			return f.storage.prepareRuntimeVolumeBackend(t.Context(), *req, false, nil)
		}},
		{"backend directory unavailable", func(t *testing.T, f *runtimeBackendFixture) (*PluginVolumeBackendInfo, error) {
			f.storage.config.VolumePluginBaseDir = filepath.Join(f.root, "blocked-backend-directory")
			require.NoError(t, os.WriteFile(f.storage.config.VolumePluginBaseDir, []byte("blocked"), 0600))
			return f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		}},
		{"canceled before attach", func(t *testing.T, f *runtimeBackendFixture) (*PluginVolumeBackendInfo, error) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			backend, err := f.storage.prepareRuntimeVolumeBackend(ctx, *f.request(runtimeBackendNewVolume), false, nil)
			require.ErrorIs(t, err, context.Canceled)
			return backend, err
		}},
		{"manager error preserves classification", func(t *testing.T, f *runtimeBackendFixture) (*PluginVolumeBackendInfo, error) {
			req := f.request(runtimeBackendNewVolume)
			req.Driver += "-missing"
			return f.storage.prepareRuntimeVolumeBackend(t.Context(), *req, false, nil)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRuntimeBackendFixture(t)
			oldRecord := f.requireHolder(t, runtimeBackendOldVolume, true)

			backend, err := test.prepare(t, f)
			require.Nil(t, backend)
			var notStarted *volume.AttachNotStartedError
			require.ErrorAs(t, err, &notStarted)
			f.requireNoSideEffects(t)
			record := f.requireHolder(t, runtimeBackendOldVolume, true)
			require.Equal(t, oldRecord, record)
			f.requireHolder(t, runtimeBackendNewVolume, false)
			require.Equal(t, f.initial, f.readInfo(t))
		})
	}
}

func TestRuntimeVolumeBackendFailures(t *testing.T) {
	t.Run("virtiofs tag alias is rejected only for mounted volumes", func(t *testing.T) {
		longID := strings.Repeat("long-volume-", 4)
		alias, err := virtiofs.DeviceTag(longID)
		require.NoError(t, err)
		require.NotEqual(t, longID, alias)
		for _, tc := range []struct {
			name       string
			existingID string
			newID      string
			hostdir    bool
			mounted    bool
		}{
			{name: "plugin long ID", existingID: longID, newID: alias, mounted: true},
			{name: "plugin short alias", existingID: alias, newID: longID, mounted: true},
			{name: "hostdir source", existingID: longID, newID: alias, hostdir: true, mounted: true},
			{name: "unmounted hostdir", existingID: longID, newID: alias, hostdir: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRuntimeBackendFixture(t)
				key := tc.existingID
				if tc.hostdir {
					key += "/source"
				} else {
					f.initial.PluginVolumeBackendInfos[key] = &PluginVolumeBackendInfo{VolumeID: tc.existingID, Driver: f.driver.Name()}
				}
				shareDir := filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw")
				f.initial.HostDirBackendInfos[key] = &HostDirBackendInfo{
					VolumeName: tc.existingID, ShareDir: shareDir, BindPath: filepath.Join(shareDir, "existing-source"),
				}
				require.NoError(t, f.storage.writeBackendFileInfo(t.Context(), runtimeBackendSandboxID, f.initial))
				var mounts []*cubebox.VolumeMounts
				if tc.mounted {
					mounts = []*cubebox.VolumeMounts{{Name: tc.existingID, ContainerPath: "/existing"}}
				}
				_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(tc.newID), false, mounts)
				if !tc.mounted {
					require.NoError(t, err, "an unused hostdir source does not create a virtiofs device")
					return
				}
				var notStarted *volume.AttachNotStartedError
				require.ErrorAs(t, err, &notStarted)
				require.ErrorContains(t, err, "virtiofs device ID")
				f.requireNoSideEffects(t)
				count, err := f.holders.Get(runtimeBackendNamespace, tc.newID)
				require.NoError(t, err)
				require.Zero(t, count)
				require.Equal(t, f.initial, f.readInfo(t))
			})
		}
	})

	t.Run("existing bind directory blocks side effects", func(t *testing.T) {
		for _, kind := range []string{"hostdir source", "plugin bind"} {
			t.Run(kind, func(t *testing.T) {
				f := newRuntimeBackendFixture(t)
				bindPath := filepath.Join(hostDirBasePath, runtimeBackendSandboxID, "rw", runtimeBackendNewVolume)
				if kind == "hostdir source" {
					f.initial.HostDirBackendInfos[runtimeBackendOldVolume+"/"+runtimeBackendNewVolume] = &HostDirBackendInfo{
						VolumeName: runtimeBackendOldVolume, ShareDir: filepath.Dir(bindPath), BindPath: bindPath,
					}
				} else {
					f.initial.PluginVolumeBackendInfos[runtimeBackendOldVolume].BindPath = bindPath
				}
				require.NoError(t, f.storage.writeBackendFileInfo(t.Context(), runtimeBackendSandboxID, f.initial))
				_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
				require.ErrorContains(t, err, "bind directory is already in use")
				var notStarted *volume.AttachNotStartedError
				require.False(t, errors.As(err, &notStarted))
				f.requireNoSideEffects(t)
				require.Equal(t, f.initial, f.readInfo(t))
			})
		}
	})

	t.Run("unsafe volume ID blocks side effects", func(t *testing.T) {
		for _, id := range []string{".", "..", "../escape", "path/volume", `path\volume`, "bad\x00volume", "bad volume"} {
			t.Run(fmt.Sprintf("%q", id), func(t *testing.T) {
				f := newRuntimeBackendFixture(t)
				_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(id), false, nil)
				var notStarted *volume.AttachNotStartedError
				require.ErrorAs(t, err, &notStarted)
				f.requireNoSideEffects(t)
			})
		}
	})

	t.Run("bind failure preserves unresolved cleanup", func(t *testing.T) {
		for _, phase := range []string{"bind", "remount"} {
			for _, cleanup := range []struct {
				name       string
				unmountErr error
				detachErr  error
			}{
				{name: "confirmed"},
				{name: "no mount", unmountErr: unix.EINVAL},
				{name: "already gone", unmountErr: unix.ENOENT},
				{name: "unmount failed", unmountErr: unix.EBUSY},
				{name: "detach failed", detachErr: errors.New("backend detach failed")},
			} {
				t.Run(phase+"/"+cleanup.name, func(t *testing.T) {
					f := newRuntimeBackendFixture(t)
					failure := errors.New(phase + " failed")
					readOnly, mode := phase == "remount", "rw"
					if readOnly {
						f.remountErr, mode = failure, "ro"
					} else {
						f.bindErr = failure
					}
					f.unmountErr, f.driver.detachErr = cleanup.unmountErr, cleanup.detachErr
					bindPath := filepath.Join(hostDirBasePath, runtimeBackendSandboxID, mode, runtimeBackendNewVolume)
					f.driver.onDetach = func(context.Context) {
						require.Equal(t, []string{bindPath}, f.unmounts, "unbind before plugin cleanup")
					}
					backend, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), readOnly, nil)
					require.Nil(t, backend)
					require.ErrorIs(t, err, failure)
					var notStarted *volume.AttachNotStartedError
					require.False(t, errors.As(err, &notStarted))
					require.Equal(t, []string{bindPath}, f.unmounts)
					stored := f.readInfo(t)
					unmounted := cleanup.unmountErr == nil || errors.Is(cleanup.unmountErr, unix.EINVAL) || errors.Is(cleanup.unmountErr, unix.ENOENT)
					if !unmounted {
						require.Empty(t, f.driver.detached)
					} else {
						require.Len(t, f.driver.detached, 1)
					}
					record := f.requireHolder(t, runtimeBackendNewVolume, !unmounted || cleanup.detachErr != nil)
					if unmounted && cleanup.detachErr == nil {
						require.Equal(t, f.initial, stored)
					} else {
						require.Contains(t, record.SandboxIDs, runtimeBackendSandboxID)
						require.Equal(t, bindPath, stored.PluginVolumeBackendInfos[runtimeBackendNewVolume].BindPath)
						require.Equal(t, f.driver.results[runtimeBackendNewVolume].Metadata, stored.PluginVolumeBackendInfos[runtimeBackendNewVolume].Metadata)
						require.Equal(t, bindPath, stored.HostDirBackendInfos[runtimeBackendNewVolume].BindPath)
						require.Equal(t, readOnly, stored.HostDirBackendInfos[runtimeBackendNewVolume].ReadOnly)
					}
				})
			}
		}
	})

	t.Run("invalid path with confirmed cleanup", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		f.driver.hostPath = filepath.Join(f.root, "outside-base")
		attachCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.driver.onAttach = cancel
		f.driver.onDetach = func(ctx context.Context) { require.NoError(t, ctx.Err()) }
		_, err := f.storage.prepareRuntimeVolumeBackend(attachCtx, *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorContains(t, err, "must be a subdirectory")
		var notStarted *volume.AttachNotStartedError
		require.False(t, errors.As(err, &notStarted))
		require.Equal(t, []volume.DetachRequest{{
			SandboxID: runtimeBackendSandboxID, Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendNewVolume,
			Driver: f.driver.Name(), Metadata: f.driver.results[runtimeBackendNewVolume].Metadata, RequireRecordedHolder: true,
		}}, f.driver.detached)
		require.Equal(t, f.initial, f.readInfo(t))
		f.requireHolder(t, runtimeBackendNewVolume, false)
	})

	t.Run("invalid path with unknown cleanup", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		f.driver.hostPath = filepath.Join(f.root, "outside-base")
		f.driver.detachErr = errors.New("backend detach failed")
		_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorIs(t, err, f.driver.detachErr)
		stored := f.readInfo(t)
		require.Equal(t, f.initial.HostDirBackendInfos, stored.HostDirBackendInfos)
		require.Equal(t, &PluginVolumeBackendInfo{
			VolumeID: runtimeBackendNewVolume, Driver: f.driver.Name(), HostPath: f.driver.hostPath,
			Metadata: f.driver.results[runtimeBackendNewVolume].Metadata,
		}, stored.PluginVolumeBackendInfos[runtimeBackendNewVolume])
		record := f.requireHolder(t, runtimeBackendNewVolume, true)
		require.Contains(t, record.SandboxIDs, runtimeBackendSandboxID)
	})

	t.Run("failed Bolt and fallback writes with unknown cleanup", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		f.reopenStorage(t, &bolt.Options{ReadOnly: true})
		require.NoError(t, os.Remove(f.storage.failoverDir()))
		f.driver.detachErr = errors.New("backend detach failed")

		_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorIs(t, err, bolterrors.ErrDatabaseReadOnly)
		require.ErrorIs(t, err, f.driver.detachErr)
		require.Len(t, f.driver.detached, 1)
		require.NoFileExists(t, filepath.Join(f.storage.failoverDir(), runtimeBackendSandboxID))
		require.Equal(t, f.initial, f.readInfo(t))
		record := f.requireHolder(t, runtimeBackendNewVolume, true)
		require.Contains(t, record.SandboxIDs, runtimeBackendSandboxID)
	})

	t.Run("unknown plugin attach is not detached", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		f.driver.attachErr = errors.New("lost plugin reply")
		_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorIs(t, err, f.driver.attachErr)
		var notStarted *volume.AttachNotStartedError
		require.False(t, errors.As(err, &notStarted))
		require.Equal(t, []string{runtimeBackendOldVolume, runtimeBackendNewVolume}, f.driver.attached)
		require.Empty(t, f.driver.detached)
		require.Equal(t, f.initial, f.readInfo(t))
	})

	t.Run("existing fallback blocks side effects", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		fallback := filepath.Join(f.storage.failoverDir(), runtimeBackendSandboxID)
		previous := []byte("previous cleanup evidence")
		require.NoError(t, os.WriteFile(fallback, previous, 0600))
		_, err := f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorContains(t, err, "pending fallback")
		var notStarted *volume.AttachNotStartedError
		require.False(t, errors.As(err, &notStarted))
		data, err := os.ReadFile(fallback)
		require.NoError(t, err)
		require.Equal(t, previous, data)
		require.Equal(t, []string{runtimeBackendOldVolume}, f.driver.attached)
	})

	t.Run("holder without a storage entry blocks side effects", func(t *testing.T) {
		f := newRuntimeBackendFixture(t)
		_, err := f.holders.Acquire(runtimeBackendNamespace, runtimeBackendNewVolume, runtimeBackendSandboxID, f.driver.Name())
		require.NoError(t, err)
		_, err = f.storage.prepareRuntimeVolumeBackend(t.Context(), *f.request(runtimeBackendNewVolume), false, nil)
		require.ErrorContains(t, err, "already holds")
		var notStarted *volume.AttachNotStartedError
		require.False(t, errors.As(err, &notStarted))
		require.Equal(t, []string{runtimeBackendOldVolume}, f.driver.attached)
		require.Empty(t, f.driver.detached)
	})
}

func TestCreatePluginVolumeCleanupAfterPathRejection(t *testing.T) {
	f := newRuntimeBackendFixture(t)
	f.driver.hostPath = filepath.Join(f.root, "outside-base")
	ctx := namespaces.WithNamespace(t.Context(), runtimeBackendNamespace)
	id := runtimeBackendSandboxID + "-create"
	create := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: id},
		ReqInfo: &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{
			cubebox.AnnotationPluginVolumeSources: fmt.Sprintf(`[{"name":%q,"driver":%q}]`, runtimeBackendNewVolume, f.driver.Name()),
		}},
	}
	info := &StorageInfo{SandboxID: id, Namespace: runtimeBackendNamespace}
	err := f.storage.attachPluginVolume(ctx, create, &cubebox.Volume{Name: runtimeBackendNewVolume}, info)
	require.ErrorContains(t, err, "must be a subdirectory")
	require.Equal(t, []string{runtimeBackendNewVolume}, create.PluginVolumeIDs)
	require.False(t, create.PluginVolumeAttachUncertain)
	require.Equal(t, f.driver.results[runtimeBackendNewVolume].Metadata, info.PluginVolumeBackendInfos[runtimeBackendNewVolume].Metadata)

	require.NoError(t, f.storage.cleanupCreateResult(ctx, info, create))
	require.Equal(t, []volume.DetachRequest{{
		SandboxID: id, Namespace: runtimeBackendNamespace, VolumeID: runtimeBackendNewVolume,
		Driver: f.driver.Name(), Metadata: f.driver.results[runtimeBackendNewVolume].Metadata, RequireRecordedHolder: true,
	}}, f.driver.detached)
	f.requireHolder(t, runtimeBackendNewVolume, false)
}
