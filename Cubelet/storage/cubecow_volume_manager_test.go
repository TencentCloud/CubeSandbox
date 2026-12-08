// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

type fakeCowEngine struct {
	createVolumePath            string
	createdVolumeSize           uint64
	createVolumeErr             error
	createVolumes               []string
	createVolumeSizes           map[string]uint64
	createSnapshots             [][2]string
	createSnapshotActivations   []bool
	createSnapshotPath          string
	createSnapshotErr           error
	createVolumeFromSnapshots   [][2]string
	createVolumeFromSnapshotErr error
	activatePaths               map[string]string
	activatedVolumes            []string
	deactivatedVolumes          []string
	activateErr                 error
	deactivateErr               error
	volumeInfos                 map[string]*cubecow.Volume
	volumeInfoErrs              map[string]error
	volumeInfoCalls             []string
	objectInfoCalls             []string
	listSnapshots               map[string][]cubecow.Snapshot
	listSnapshotsErr            error
	deletedVolumes              []string
	deletedSnapshots            []string
	deleteVolumeErr             error
	deleteSnapshotErr           error
	deleteErrByName             map[string]error
	resizeErr                   error
	resizedVolumes              map[string]uint64
	metrics                     map[string]uint64
	metricsErr                  error
	exportSnapshots             []string
	exportUUIDPrefix            string
	exportErr                   error
	importedLvols               [][2]string
	importErr                   error
}

// ImportLvol makes the fake a cowVolumeImporter: cross-node create imports
// each disk under the sandbox's own name.
func (f *fakeCowEngine) ImportLvol(name, remoteUUID string) (string, error) {
	f.importedLvols = append(f.importedLvols, [2]string{name, remoteUUID})
	if f.importErr != nil {
		return "", f.importErr
	}
	path := "/dev/mapper/" + name
	if f.volumeInfos == nil {
		f.volumeInfos = map[string]*cubecow.Volume{}
	}
	f.volumeInfos[name] = &cubecow.Volume{DevicePath: path, SizeBytes: 8 << 20}
	return path, nil
}

func (f *fakeCowEngine) CreateVolume(name string, sizeBytes uint64) (string, error) {
	f.createVolumes = append(f.createVolumes, name)
	if f.createVolumeSizes == nil {
		f.createVolumeSizes = map[string]uint64{}
	}
	f.createVolumeSizes[name] = sizeBytes
	if f.volumeInfos == nil {
		f.volumeInfos = map[string]*cubecow.Volume{}
	}
	if f.createVolumeErr != nil {
		return f.createVolumePath, f.createVolumeErr
	}
	if _, exists := f.volumeInfos[name]; exists {
		return "", &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)}
	}
	if f.createdVolumeSize != 0 {
		sizeBytes = f.createdVolumeSize
	}
	f.volumeInfos[name] = &cubecow.Volume{DevicePath: f.createVolumePath, SizeBytes: sizeBytes}
	return f.createVolumePath, nil
}

func (f *fakeCowEngine) CreateSnapshotFromVolume(sourceName, snapshotName string, activate bool) (string, error) {
	f.createSnapshots = append(f.createSnapshots, [2]string{sourceName, snapshotName})
	f.createSnapshotActivations = append(f.createSnapshotActivations, activate)
	if f.createSnapshotErr != nil {
		return f.createSnapshotPath, f.createSnapshotErr
	}
	path := f.createSnapshotPath
	// activate=false may return an empty path (template rootfs commit);
	// only invent a mapper path when activation was requested.
	if path == "" && activate {
		path = "/dev/mapper/" + snapshotName
	}
	if f.volumeInfos == nil {
		f.volumeInfos = map[string]*cubecow.Volume{}
	}
	if _, ok := f.volumeInfos[snapshotName]; !ok {
		f.volumeInfos[snapshotName] = &cubecow.Volume{DevicePath: path, SizeBytes: 8 << 20}
	}
	if f.listSnapshots == nil {
		f.listSnapshots = map[string][]cubecow.Snapshot{}
	}
	f.listSnapshots[sourceName] = append(f.listSnapshots[sourceName], cubecow.Snapshot{
		Name:         snapshotName,
		OriginVolume: sourceName,
		DevicePath:   path,
	})
	return path, nil
}

func (f *fakeCowEngine) CreateVolumeFromSnapshot(sourceSnapshot, volumeName string) (string, error) {
	f.createVolumes = append(f.createVolumes, volumeName)
	if f.createVolumeFromSnapshots == nil {
		f.createVolumeFromSnapshots = [][2]string{}
	}
	f.createVolumeFromSnapshots = append(f.createVolumeFromSnapshots, [2]string{sourceSnapshot, volumeName})
	if f.createVolumeFromSnapshotErr != nil {
		return "", f.createVolumeFromSnapshotErr
	}
	path := f.createVolumePath
	if path == "" {
		path = "/dev/mapper/" + volumeName
	}
	if f.volumeInfos == nil {
		f.volumeInfos = map[string]*cubecow.Volume{}
	}
	size := uint64(8 << 20)
	if src := f.volumeInfos[sourceSnapshot]; src != nil && src.SizeBytes > 0 {
		size = src.SizeBytes
	}
	f.volumeInfos[volumeName] = &cubecow.Volume{DevicePath: path, SizeBytes: size}
	return path, nil
}

func (f *fakeCowEngine) ActivateVolume(name string) (string, error) {
	f.activatedVolumes = append(f.activatedVolumes, name)
	if f.activateErr != nil {
		return "", f.activateErr
	}
	path := "/dev/mapper/" + name
	if f.activatePaths != nil {
		if p, ok := f.activatePaths[name]; ok {
			path = p
		}
	}
	if f.volumeInfos == nil {
		f.volumeInfos = map[string]*cubecow.Volume{}
	}
	info := f.volumeInfos[name]
	if info == nil {
		info = &cubecow.Volume{}
		f.volumeInfos[name] = info
	}
	info.DevicePath = path
	return path, nil
}

func (f *fakeCowEngine) DeactivateVolume(name string) error {
	f.deactivatedVolumes = append(f.deactivatedVolumes, name)
	if f.deactivateErr != nil {
		return f.deactivateErr
	}
	if f.volumeInfos != nil && f.volumeInfos[name] != nil {
		f.volumeInfos[name].DevicePath = ""
	}
	return nil
}

func (f *fakeCowEngine) DeleteVolume(name string) error {
	f.deletedVolumes = append(f.deletedVolumes, name)
	if err, ok := f.deleteErrByName[name]; ok {
		return err
	}
	if f.deleteVolumeErr != nil {
		return f.deleteVolumeErr
	}
	delete(f.volumeInfos, name)
	return nil
}

func (f *fakeCowEngine) DeleteSnapshot(name string) error {
	f.deletedSnapshots = append(f.deletedSnapshots, name)
	if err, ok := f.deleteErrByName[name]; ok {
		return err
	}
	return f.deleteSnapshotErr
}

func (f *fakeCowEngine) ResizeVolume(name string, newSizeBytes uint64) (uint64, uint64, error) {
	if f.resizeErr != nil {
		return 0, 0, f.resizeErr
	}
	if f.resizedVolumes == nil {
		f.resizedVolumes = map[string]uint64{}
	}
	f.resizedVolumes[name] = newSizeBytes
	if f.volumeInfos == nil {
		f.volumeInfos = map[string]*cubecow.Volume{}
	}
	info := f.volumeInfos[name]
	if info == nil {
		info = &cubecow.Volume{DevicePath: "/dev/mapper/" + name}
		f.volumeInfos[name] = info
	}
	oldSize := info.SizeBytes
	info.SizeBytes = newSizeBytes
	return oldSize, newSizeBytes, nil
}

func (f *fakeCowEngine) GetVolumeInfo(name string) (*cubecow.Volume, error) {
	f.volumeInfoCalls = append(f.volumeInfoCalls, name)
	if err := f.volumeInfoErrs[name]; err != nil {
		return nil, err
	}
	if f.volumeInfos == nil {
		return nil, nil
	}
	return f.volumeInfos[name], nil
}

func (f *fakeCowEngine) GetObjectInfo(name string) (*cubecow.Volume, error) {
	f.objectInfoCalls = append(f.objectInfoCalls, name)
	if err := f.volumeInfoErrs[name]; err != nil {
		return nil, err
	}
	if f.volumeInfos == nil {
		return nil, nil
	}
	return f.volumeInfos[name], nil
}

func (f *fakeCowEngine) ListSnapshots(volumeName string, pageSize uint64, pageToken string) (*cubecow.ListSnapshotsResult, error) {
	_ = pageSize
	_ = pageToken
	if f.listSnapshotsErr != nil {
		return nil, f.listSnapshotsErr
	}
	return &cubecow.ListSnapshotsResult{Snapshots: f.listSnapshots[volumeName]}, nil
}

func (f *fakeCowEngine) GetMetrics() (map[string]uint64, error) {
	if f.metricsErr != nil {
		return nil, f.metricsErr
	}
	if f.metrics == nil {
		return map[string]uint64{}, nil
	}
	return f.metrics, nil
}

func (f *fakeCowEngine) ExportSnapshot(name string) (string, error) {
	f.exportSnapshots = append(f.exportSnapshots, name)
	if f.exportErr != nil {
		return "", f.exportErr
	}
	prefix := f.exportUUIDPrefix
	if prefix == "" {
		prefix = "export-"
	}
	return prefix + name, nil
}

func stubInitDefaultMediumDevice(t *testing.T, fn func(string) error) {
	t.Helper()
	previousInit := initDefaultMediumDevice
	initDefaultMediumDevice = fn
	t.Cleanup(func() {
		initDefaultMediumDevice = previousInit
	})
}

func TestCreateDefaultMediumVolumeFormatsNewVolume(t *testing.T) {
	engine := &fakeCowEngine{createVolumePath: "/dev/mapper/sb-sb1-data"}
	manager := &CowVolumeManager{engine: engine}

	var formatted []string
	stubInitDefaultMediumDevice(t, func(devicePath string) error {
		formatted = append(formatted, devicePath)
		return nil
	})

	volume, err := manager.CreateDefaultMediumVolume(context.Background(), "sb1", "data", 0, 1024)
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, []string{"/dev/mapper/sb-sb1-data"}, formatted)
	assert.Empty(t, engine.deletedVolumes)
	assert.Equal(t, "sb-sb1-data", volume.VolumeName)
	assert.Equal(t, cowKindVolume, volume.Kind)
}

func TestCreateDefaultMediumVolumeSkipsFormatForExistingVolume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gen    uint32
		volume string
		s3     bool
	}{
		{name: "legacy", volume: "sb-sb1-data"},
		{name: "same generation XFS", gen: 23, volume: "sb-sb1-data-gen23"},
		{name: "same generation S3", gen: 23, volume: "sb-sb1-data-gen23", s3: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/dev/mapper/existing"
			engine := &fakeCowEngine{
				volumeInfos:   map[string]*cubecow.Volume{tc.volume: {DevicePath: path}},
				activatePaths: map[string]string{tc.volume: path},
			}
			var store cow.Store = &XfsCow{engine: engine}
			if tc.s3 {
				store = &S3Cow{engine: engine}
			}
			stubInitDefaultMediumDevice(t, func(string) error {
				t.Error("retry must not format an existing volume")
				return nil
			})

			volume, err := store.CreateDefaultMediumVolume(t.Context(), "sb1", "data", tc.gen, 1024)
			require.NoError(t, err)
			require.NotNil(t, volume)
			assert.Empty(t, engine.deletedVolumes)
			assert.Equal(t, []string{tc.volume}, engine.createVolumes)
			assert.Equal(t, tc.volume, volume.VolumeName)
			assert.Equal(t, uint32(0), volume.Gen)
			assert.Equal(t, path, volume.FilePath)
		})
	}
}

func TestCreateDefaultMediumVolumeCleansUpWhenFormatFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gen    uint32
		volume string
		s3     bool
	}{
		{name: "legacy", volume: "sb-sb1-data"},
		{name: "generation XFS", gen: 23, volume: "sb-sb1-data-gen23"},
		{name: "generation S3", gen: 23, volume: "sb-sb1-data-gen23", s3: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &fakeCowEngine{createVolumePath: "/dev/mapper/" + tc.volume}
			var store cow.Store = &XfsCow{engine: engine}
			if tc.s3 {
				store = &S3Cow{engine: engine}
			}
			stubInitDefaultMediumDevice(t, func(string) error { return errors.New("format failed") })
			volume, err := store.CreateDefaultMediumVolume(t.Context(), "sb1", "data", tc.gen, 1024)
			require.Nil(t, volume)
			require.ErrorContains(t, err, "initialize cubecow default medium")
			assert.Equal(t, []string{tc.volume}, engine.deletedVolumes)
			assert.Empty(t, engine.volumeInfos)
		})
	}
}

func TestCreateTemplateBuildRootfsFormatsNewVolume(t *testing.T) {
	engine := &fakeCowEngine{createVolumePath: "/dev/mapper/tpl-tpl1-build-rootfs"}
	manager := &CowVolumeManager{engine: engine}

	var formatted []string
	stubInitDefaultMediumDevice(t, func(devicePath string) error {
		formatted = append(formatted, devicePath)
		return nil
	})

	volume, err := manager.CreateTemplateBuildRootfs(context.Background(), "tpl1", 1024)
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, []string{"tpl-tpl1-build-rootfs"}, engine.createVolumes)
	assert.Equal(t, []string{"/dev/mapper/tpl-tpl1-build-rootfs"}, formatted)
	assert.Equal(t, "tpl-tpl1-build-rootfs", volume.VolumeName)
	assert.Equal(t, cowKindVolume, volume.Kind)
}

func TestCommitTemplateRootfsCreatesSnapshotKind(t *testing.T) {
	engine := &fakeCowEngine{
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-rootfs": {SizeBytes: 1024},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CommitTemplateRootfs(context.Background(), "sb-sandbox-rootfs-gen3", "snap")
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, [][2]string{{"sb-sandbox-rootfs-gen3", "tpl-snap-rootfs"}}, engine.createSnapshots)
	assert.Equal(t, []bool{false}, engine.createSnapshotActivations)
	assert.Equal(t, "tpl-snap-rootfs", volume.VolumeName)
	assert.Equal(t, cowKindSnapshot, volume.Kind)
	assert.Empty(t, volume.FilePath)
}

func TestCommitTemplateMemoryProducesActivatedSnapshot(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/dev/mapper/tpl-snap-memory",
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-memory": {DevicePath: "/dev/mapper/tpl-snap-memory", SizeBytes: 4096},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CommitTemplateMemory(context.Background(), "tpl-base-memory", "snap", 4096)
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, [][2]string{{"tpl-base-memory", "tpl-snap-memory"}}, engine.createSnapshots)
	// The cloned memory snapshot is the base of subsequent incremental
	// writes, so it must be activated (callers immediately stream pages
	// into the returned dev path).
	assert.Equal(t, []bool{true}, engine.createSnapshotActivations)
	assert.Equal(t, "tpl-snap-memory", volume.VolumeName)
	assert.Equal(t, cowKindSnapshot, volume.Kind)
	assert.Equal(t, "/dev/mapper/tpl-snap-memory", volume.FilePath)
	assert.Equal(t, uint64(4096), volume.SizeBytes)
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.objectInfoCalls)

	object, err := cubecowVolumeToSnapshotObject(context.Background(), manager, volume)
	require.NoError(t, err)
	assert.Equal(t, "/dev/mapper/tpl-snap-memory", object.DevPath)
	assert.Equal(t, uint64(4096), object.SizeBytes)
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.objectInfoCalls,
		"conversion should reuse the resolved path and size")
}

func TestCommitTemplateMemoryRejectsAlreadyExists(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotErr: &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CommitTemplateMemory(context.Background(), "tpl-base-memory", "snap", 0)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	assert.Nil(t, volume)
	// The snapshot was never produced, so we must NOT issue a follow-up
	// DeleteSnapshot that would erase whatever the existing tpl-snap-memory
	// is actually backing.
	assert.Empty(t, engine.deletedSnapshots)
}

func TestCommitTemplateMemoryCleansUpWhenClonedSizeTooSmall(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/dev/mapper/tpl-snap-memory",
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-memory": {DevicePath: "/dev/mapper/tpl-snap-memory", SizeBytes: 512},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CommitTemplateMemory(context.Background(), "tpl-base-memory", "snap", 4096)
	require.Error(t, err)
	assert.Nil(t, volume)
	assert.Contains(t, err.Error(), "is smaller than requested")
	// Hard-clean the clone so a retry doesn't trip the AlreadyExists guard
	// against a half-baked snapshot we just produced.
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.deletedSnapshots)
}

func TestCreateMemoryVolumeUsesVolumeKind(t *testing.T) {
	engine := &fakeCowEngine{createVolumePath: "/dev/mapper/tpl-snap-memory"}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CreateMemoryVolume(context.Background(), "snap", 1024)
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.createVolumes)
	assert.Equal(t, "tpl-snap-memory", volume.VolumeName)
	assert.Equal(t, cowKindVolume, volume.Kind)
	assert.Equal(t, "/dev/mapper/tpl-snap-memory", volume.FilePath)
}

func TestCloneSandboxMemory(t *testing.T) {
	source := "tpl-snap-pause-memory-snap"
	dest := SandboxMemoryName("sb1")
	stores := []struct {
		name string
		new  func(*fakeCowEngine) cow.Store
	}{
		{"xfs", func(e *fakeCowEngine) cow.Store { return &XfsCow{engine: e} }},
		{"s3", func(e *fakeCowEngine) cow.Store { return &S3Cow{engine: e} }},
	}
	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			engine := &fakeCowEngine{}
			store := tc.new(engine)
			volume, err := store.CloneSandboxMemory(context.Background(), "sb1", source)
			require.NoError(t, err)
			require.NotNil(t, volume)
			assert.Equal(t, dest, volume.VolumeName)
			assert.Equal(t, cowKindVolume, volume.Kind)
			assert.Equal(t, [][2]string{{source, dest}}, engine.createVolumeFromSnapshots)
			assert.NotEmpty(t, volume.FilePath)
		})
		t.Run(tc.name+"/already exists", func(t *testing.T) {
			engine := &fakeCowEngine{
				createVolumeFromSnapshotErr: &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)},
				volumeInfos:                 map[string]*cubecow.Volume{dest: {}},
				activatePaths:               map[string]string{dest: "/dev/mapper/" + dest},
			}
			store := tc.new(engine)
			volume, err := store.CloneSandboxMemory(context.Background(), "sb1", source)
			require.NoError(t, err)
			require.Equal(t, dest, volume.VolumeName)
			assert.Equal(t, cowKindVolume, volume.Kind)
			assert.Equal(t, "/dev/mapper/"+dest, volume.FilePath)
		})
		t.Run(tc.name+"/empty ids", func(t *testing.T) {
			store := tc.new(&fakeCowEngine{})
			_, err := store.CloneSandboxMemory(context.Background(), "", source)
			require.Error(t, err)
			_, err = store.CloneSandboxMemory(context.Background(), "sb1", "")
			require.Error(t, err)
		})
		t.Run(tc.name+"/volume source", func(t *testing.T) {
			volSrc := "tpl-snap-pause-memory"
			engine := &fakeCowEngine{}
			store := tc.new(engine)
			volume, err := store.CloneSandboxMemory(context.Background(), "sb1", volSrc)
			require.NoError(t, err)
			require.Equal(t, dest, volume.VolumeName)
			assert.Equal(t, cowKindVolume, volume.Kind)
			assert.Equal(t, [][2]string{{volSrc, dest}}, engine.createVolumeFromSnapshots)
			assert.Empty(t, engine.createSnapshots)
			assert.Empty(t, engine.deletedSnapshots)
		})
	}
}

func TestTemplateArtifactsRejectAlreadyExists(t *testing.T) {
	alreadyExists := &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)}

	t.Run("build rootfs", func(t *testing.T) {
		engine := &fakeCowEngine{createVolumeErr: alreadyExists}
		manager := &CowVolumeManager{engine: engine}

		volume, err := manager.CreateTemplateBuildRootfs(context.Background(), "snap", 1024)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrCowObjectAlreadyExists))
		assert.Nil(t, volume)
		assert.Empty(t, engine.deletedVolumes)
	})

	t.Run("rootfs snapshot", func(t *testing.T) {
		engine := &fakeCowEngine{createSnapshotErr: alreadyExists}
		manager := &CowVolumeManager{engine: engine}

		volume, err := manager.CommitTemplateRootfs(context.Background(), "sb-sandbox-rootfs-gen1", "snap")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrCowObjectAlreadyExists))
		assert.Nil(t, volume)
		assert.Empty(t, engine.deletedSnapshots)
	})

	t.Run("memory volume", func(t *testing.T) {
		engine := &fakeCowEngine{createVolumeErr: alreadyExists}
		manager := &CowVolumeManager{engine: engine}

		volume, err := manager.CreateMemoryVolume(context.Background(), "snap", 1024)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrCowObjectAlreadyExists))
		assert.Nil(t, volume)
		assert.Empty(t, engine.deletedVolumes)
	})
}

func TestCreateMemoryVolumeResizesSmallNewVolume(t *testing.T) {
	engine := &fakeCowEngine{
		createVolumePath:  "/dev/mapper/tpl-snap-memory",
		createdVolumeSize: 512,
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CreateMemoryVolume(context.Background(), "snap", 1024)
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, uint64(1024), engine.resizedVolumes["tpl-snap-memory"])
	assert.Empty(t, engine.deletedVolumes)
}

func TestCreateMemoryVolumeCleansUpWhenResizeFails(t *testing.T) {
	engine := &fakeCowEngine{
		createVolumePath:  "/dev/mapper/tpl-snap-memory",
		createdVolumeSize: 512,
		resizeErr:         errors.New("resize failed"),
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.CreateMemoryVolume(context.Background(), "snap", 1024)
	require.Error(t, err)
	assert.Nil(t, volume)
	assert.Contains(t, err.Error(), "resize cubecow volume")
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.deletedVolumes)
}

func TestRollbackDeriveNewGenResizesSmallSnapshot(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/dev/mapper/sb-sandbox-rootfs-gen2",
		volumeInfos: map[string]*cubecow.Volume{
			"sb-sandbox-rootfs-gen2": {DevicePath: "/dev/mapper/sb-sandbox-rootfs-gen2", SizeBytes: 1024},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 2, 2048)
	require.NoError(t, err)
	require.NotNil(t, volume)

	assert.Equal(t, [][2]string{{"tpl-snap-rootfs", "sb-sandbox-rootfs-gen2"}}, engine.createSnapshots)
	assert.Equal(t, []bool{true}, engine.createSnapshotActivations)
	assert.Equal(t, uint64(2048), engine.resizedVolumes["sb-sandbox-rootfs-gen2"])
	assert.Equal(t, "sb-sandbox-rootfs-gen2", volume.VolumeName)
	assert.Equal(t, cowKindSnapshot, volume.Kind)
	assert.Equal(t, uint32(2), volume.Gen)
}

func TestRollbackDeriveNewGenDerivesVolumeWhenSourceSmallerThanDesired(t *testing.T) {
	engine := &fakeCowEngine{
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-rootfs":        {DevicePath: "/mnt/cow/tpl-snap-rootfs", SizeBytes: 1024},
			"sb-sandbox-rootfs-gen0": {DevicePath: "/mnt/cow/sb-sandbox-rootfs-gen0", SizeBytes: 1024},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 0, 4096)
	require.NoError(t, err)
	require.NotNil(t, volume)

	assert.Empty(t, engine.createSnapshots)
	assert.Equal(t, [][2]string{{"tpl-snap-rootfs", "sb-sandbox-rootfs-gen0"}}, engine.createVolumeFromSnapshots)
	assert.Equal(t, uint64(4096), engine.resizedVolumes["sb-sandbox-rootfs-gen0"])
	assert.Equal(t, "sb-sandbox-rootfs-gen0", volume.VolumeName)
	assert.Equal(t, cowKindVolume, volume.Kind)
	assert.Equal(t, uint32(0), volume.Gen)
	assert.True(t, volume.Resized)
}

func TestRollbackDeriveNewGenResizeIsRetryIdempotent(t *testing.T) {
	t.Run("first_attempt_succeeds_second_attempt_reuses_resized_volume", func(t *testing.T) {
		engine := &fakeCowEngine{
			volumeInfos: map[string]*cubecow.Volume{
				"tpl-snap-rootfs": {DevicePath: "/mnt/cow/tpl-snap-rootfs", SizeBytes: 2048},
			},
		}
		manager := &CowVolumeManager{engine: engine}

		first, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 0, 4096)
		require.NoError(t, err)
		require.Equal(t, cowKindVolume, first.Kind)
		require.True(t, first.Resized)

		// Second attempt hits AlreadyExists from the engine; it must reuse the
		// already-resized volume without deleting or failing.
		engine.createVolumeFromSnapshotErr = &cubecow.CowError{
			Code:  cubecow.SemAlreadyExists,
			RawRC: int32(cubecow.SemAlreadyExists),
		}
		engine.resizedVolumes = nil

		second, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 0, 4096)
		require.NoError(t, err)
		require.NotNil(t, second)
		assert.Equal(t, first.VolumeName, second.VolumeName)
		assert.Equal(t, first.FilePath, second.FilePath)
		assert.Equal(t, cowKindVolume, second.Kind)
		assert.True(t, second.Resized)
		assert.Empty(t, engine.resizedVolumes, "already-large-enough volume should not be resized again")
		assert.Empty(t, engine.deletedVolumes)
	})

	t.Run("retry_resizes_existing_unresized_volume_to_desired_size", func(t *testing.T) {
		engine := &fakeCowEngine{
			createVolumeFromSnapshotErr: &cubecow.CowError{
				Code:  cubecow.SemAlreadyExists,
				RawRC: int32(cubecow.SemAlreadyExists),
			},
			volumeInfos: map[string]*cubecow.Volume{
				"tpl-snap-rootfs":        {DevicePath: "/mnt/cow/tpl-snap-rootfs", SizeBytes: 2048},
				"sb-sandbox-rootfs-gen0": {DevicePath: "/mnt/cow/sb-sandbox-rootfs-gen0", SizeBytes: 2048},
			},
		}
		manager := &CowVolumeManager{engine: engine}

		vol, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 0, 4096)
		require.NoError(t, err)
		require.NotNil(t, vol)
		assert.Equal(t, uint64(4096), engine.resizedVolumes["sb-sandbox-rootfs-gen0"])
		assert.Equal(t, "/mnt/cow/sb-sandbox-rootfs-gen0", vol.FilePath)
		assert.Equal(t, cowKindVolume, vol.Kind)
		assert.True(t, vol.Resized)
		assert.Empty(t, engine.deletedVolumes)
	})
}

func TestRollbackDeriveNewGenSkipsRedundantVolumeInfoWhenSourceAlreadyLargeEnough(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/mnt/cow/sb-sandbox-rootfs-gen0",
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-rootfs": {DevicePath: "/mnt/cow/tpl-snap-rootfs", SizeBytes: 4096},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 0, 4096)
	require.NoError(t, err)
	require.NotNil(t, volume)

	assert.Equal(t, []string{"tpl-snap-rootfs"}, engine.objectInfoCalls)
	assert.Empty(t, engine.volumeInfoCalls, "same-size hot path must not stat derived snapshot again")
	assert.Equal(t, [][2]string{{"tpl-snap-rootfs", "sb-sandbox-rootfs-gen0"}}, engine.createSnapshots)
	assert.Equal(t, cowKindSnapshot, volume.Kind)
	assert.False(t, volume.Resized)
}

func TestResolveDevPathActivatesInactiveObject(t *testing.T) {
	engine := &fakeCowEngine{
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-memory": {DevicePath: ""},
		},
		activatePaths: map[string]string{
			"tpl-snap-memory": "/dev/mapper/tpl-snap-memory",
		},
	}
	manager := &CowVolumeManager{engine: engine}

	devPath, err := manager.ResolveDevPath(context.Background(), "tpl-snap-memory", cowKindVolume)
	require.NoError(t, err)
	assert.Equal(t, "/dev/mapper/tpl-snap-memory", devPath)
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.activatedVolumes)
}

func TestDeactivateByKindCallsEngine(t *testing.T) {
	engine := &fakeCowEngine{}
	manager := &CowVolumeManager{engine: engine}

	require.NoError(t, manager.DeactivateByKind(context.Background(), "tpl-snap-memory", cowKindVolume))
	assert.Equal(t, []string{"tpl-snap-memory"}, engine.deactivatedVolumes)
}

// An existing gen derived from the same volume is accepted. The reflink engine
// lists snapshots only of a volume, so this holds for a volume source only.
// Template and pause rootfs (tpl-<id>-rootfs) are snapshots; for those see the
// next test.
func TestRollbackDeriveNewGenAcceptsExistingSameOrigin(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotErr: &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)},
		volumeInfos: map[string]*cubecow.Volume{
			"sb-sandbox-rootfs-gen2": {DevicePath: "/dev/mapper/existing", SizeBytes: 4096},
		},
		listSnapshots: map[string][]cubecow.Snapshot{
			"base-volume": {
				{Name: "sb-sandbox-rootfs-gen2", OriginVolume: "base-volume", SizeBytes: 4096, DevicePath: "/dev/mapper/existing"},
			},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "base-volume", 2, 4096)
	require.NoError(t, err)
	require.NotNil(t, volume)
	assert.Equal(t, "/dev/mapper/existing", volume.FilePath)
}

// When the source is itself a snapshot, such as the pause snapshot a resume
// derives from, the reflink engine lists nothing for it, so an existing gen
// cannot be confirmed and the derive reports a collision (#1847).
func TestRollbackDeriveNewGenRejectsExistingFromSnapshotSource(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotErr: &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)},
		volumeInfos: map[string]*cubecow.Volume{
			"sb-sandbox-rootfs-gen0": {DevicePath: "/dev/mapper/existing", SizeBytes: 4096},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 0, 4096)
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	assert.Nil(t, volume)
}

// The derived name is the one SandboxRootfsName gives, so a resume retry
// resolves and deletes the object the derive created.
func TestRollbackDeriveNewGenUsesSandboxRootfsName(t *testing.T) {
	engine := &fakeCowEngine{}
	manager := &CowVolumeManager{engine: engine}

	_, err := manager.RollbackDeriveNewGen(context.Background(), " sandbox ", "tpl-snap-rootfs", 0, 0)
	require.NoError(t, err)
	require.Equal(t, [][2]string{{"tpl-snap-rootfs", SandboxRootfsName(" sandbox ", 0)}}, engine.createSnapshots)
}

func TestRollbackDeriveNewGenRejectsExistingDifferentOrigin(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotErr: &cubecow.CowError{Code: cubecow.SemAlreadyExists, RawRC: int32(cubecow.SemAlreadyExists)},
		listSnapshots: map[string][]cubecow.Snapshot{
			"tpl-snap-rootfs": {
				{Name: "other", OriginVolume: "tpl-snap-rootfs"},
			},
		},
	}
	manager := &CowVolumeManager{engine: engine}

	volume, err := manager.RollbackDeriveNewGen(context.Background(), "sandbox", "tpl-snap-rootfs", 2, 4096)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	assert.Nil(t, volume)
}

func TestResolveDynamicVolumePathsFillsEmptyDevicePath(t *testing.T) {
	t.Run("s3", func(t *testing.T) {
		engine := &fakeCowEngine{activatePaths: map[string]string{
			"sb-1-rootfs-gen0": "/dev/nvme1n1",
		}}
		s := &local{s3CowManager: &S3Cow{engine: engine}}
		info := &StorageInfo{
			Backend: cow.BackendS3,
			Volumes: map[string]*BackendFileInfo{
				"root": {VolumeName: "sb-1-rootfs-gen0", Kind: cowKindVolume},
				"keep": {VolumeName: "already", Kind: cowKindVolume, FilePath: "/dev/nvme0n1"},
			},
		}
		require.NoError(t, s.resolveDynamicVolumePaths(context.Background(), info))
		require.Equal(t, "/dev/nvme1n1", info.Volumes["root"].FilePath)
		require.Equal(t, "/dev/nvme0n1", info.Volumes["keep"].FilePath)
		require.Equal(t, []string{"sb-1-rootfs-gen0"}, engine.activatedVolumes)
	})

	t.Run("cubestor", func(t *testing.T) {
		cubestor := &fakeCowVolumeManager{resolvePaths: map[string]string{
			"sb-2-rootfs-gen0": "/dev/nvme2n1",
		}}
		s := &local{cubestorManager: cubestor}
		info := &StorageInfo{
			Backend: cow.BackendCubestor,
			Volumes: map[string]*BackendFileInfo{
				"root": {VolumeName: "sb-2-rootfs-gen0", Kind: cowKindSnapshot},
				"keep": {VolumeName: "already", Kind: cowKindVolume, FilePath: "/dev/nvme0n1"},
			},
		}
		require.NoError(t, s.resolveDynamicVolumePaths(context.Background(), info))
		require.Equal(t, "/dev/nvme2n1", info.Volumes["root"].FilePath)
		require.Equal(t, "/dev/nvme0n1", info.Volumes["keep"].FilePath)
		require.Equal(t, []fakeCowResolveCall{{name: "sb-2-rootfs-gen0", kind: cowKindSnapshot}}, cubestor.resolveCalls)
	})
}
