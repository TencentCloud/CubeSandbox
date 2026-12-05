// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
	"google.golang.org/protobuf/proto"
)

func runtimeVolumeRestoreSourceAllowed(ctx context.Context, mode string, annotations map[string]string) bool {
	if strings.TrimSpace(annotations[constants.CubeAnnotationAppSnapshotTemplateID]) == "" {
		return false
	}
	rootfsOnly := strings.EqualFold(strings.TrimSpace(annotations[constants.CubeAnnotationRestoreRootfsOnly]), "true")
	return mode == snapshotmode.Full.String() && (!rootfsOnly || IsEvacuationReplay(ctx)) ||
		mode == snapshotmode.FsOnly.String() && IsEvacuationReplay(ctx)
}

// ParseRuntimeVolumeRestoreMounts reads the frozen device inputs, not attach
// receipts. The volume row identity is checked by normal Create admission.
func ParseRuntimeVolumeRestoreMounts(raw string) ([]cubebox.RuntimeVolumeRestoreMount, error) {
	if raw == "" {
		return nil, nil
	}
	var records []struct {
		cubebox.RuntimeVolumeRestoreMount
		Readonly *bool `json:"readonly"`
	}
	if err := json.Unmarshal([]byte(raw), &records); err != nil {
		return nil, fmt.Errorf("decode runtime volume restore mounts: %w", err)
	}
	if records == nil {
		return nil, errors.New("runtime volume restore mounts must be an array")
	}
	mounts := make([]cubebox.RuntimeVolumeRestoreMount, 0, len(records))
	for _, record := range records {
		mount := record.RuntimeVolumeRestoreMount
		if mount.VolumeID == "" || strings.TrimSpace(mount.VolumeID) != mount.VolumeID || strings.ContainsRune(mount.VolumeID, 0) ||
			mount.VolumeRecordID == 0 || uint64(uint(mount.VolumeRecordID)) != mount.VolumeRecordID || record.Readonly == nil ||
			!path.IsAbs(mount.ContainerPath) || mount.ContainerPath == "/" || path.Clean(mount.ContainerPath) != mount.ContainerPath || strings.ContainsRune(mount.ContainerPath, 0) {
			return nil, errors.New("invalid runtime volume restore mount")
		}
		mount.Readonly = *record.Readonly
		for _, previous := range mounts {
			if previous.VolumeID == mount.VolumeID || previous.ContainerPath == mount.ContainerPath ||
				strings.HasPrefix(previous.ContainerPath, mount.ContainerPath+"/") || strings.HasPrefix(mount.ContainerPath, previous.ContainerPath+"/") {
				return nil, errors.New("conflicting runtime volume restore mounts")
			}
		}
		mounts = append(mounts, mount)
	}
	return mounts, nil
}

// SnapshotRuntimeVolumeRestoreInputs validates the snapshot's frozen request,
// before caller/template merging, and returns only the saved runtime devices.
func SnapshotRuntimeVolumeRestoreInputs(req *types.CreateCubeSandboxReq) (string, error) {
	if req == nil {
		return "", nil
	}
	raw, captured := req.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts]
	if !captured {
		return "", nil
	}
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("runtime volume snapshot inputs are empty")
	}
	mounts, err := ParseRuntimeVolumeRestoreMounts(raw)
	if err != nil || len(mounts) == 0 {
		return "", err
	}
	if len(req.Containers) != 1 || req.Containers[0] == nil {
		return "", errors.New("runtime volume snapshot restore requires one saved container")
	}
	var entries []pluginVolumeMountEntry
	if err := json.Unmarshal([]byte(req.Annotations[AnnotationPluginVolumeMounts]), &entries); err != nil {
		return "", fmt.Errorf("read saved plugin mounts: %w", err)
	}
	pluginMounts := make(map[string]pluginVolumeMountEntry, len(entries))
	for _, entry := range entries {
		if _, duplicate := pluginMounts[entry.Name]; duplicate {
			return "", errors.New("runtime volume snapshot inputs contain duplicate plugin mounts")
		}
		pluginMounts[entry.Name] = entry
	}
	for _, mount := range mounts {
		entry, found := pluginMounts[mount.VolumeID]
		if !found || entry.ContainerPath != mount.ContainerPath || entry.Readonly != mount.Readonly {
			return "", errors.New("runtime volume snapshot inputs do not match the saved plugin mounts")
		}
		volumeCount, mountCount := 0, 0
		for _, volume := range req.Volumes {
			if volume == nil || volume.Name != mount.VolumeID {
				continue
			}
			if volume.VolumeSource != nil && (volume.VolumeSource.PluginVolume == nil || volume.VolumeSource.PluginVolume.Driver == "") {
				return "", errors.New("runtime volume snapshot inputs have no saved plugin source")
			}
			volumeCount++
		}
		for _, saved := range req.Containers[0].VolumeMounts {
			if saved.GetName() != mount.VolumeID {
				continue
			}
			if saved.GetContainerPath() != mount.ContainerPath || saved.GetReadonly() != mount.Readonly {
				return "", errors.New("runtime volume snapshot inputs do not match the saved container mounts")
			}
			mountCount++
		}
		if volumeCount != 1 || mountCount != 1 {
			return "", errors.New("runtime volume snapshot inputs require one saved volume and mount")
		}
	}
	payload, err := json.Marshal(mounts)
	return string(payload), err
}

func runtimeVolumeRestoreRows(mounts []cubebox.RuntimeVolumeRestoreMount, expectedRows map[string]uint) (map[string]uint, error) {
	if len(mounts) == 0 {
		return expectedRows, nil
	}
	rows := maps.Clone(expectedRows)
	if rows == nil {
		rows = make(map[string]uint, len(mounts))
	}
	for _, mount := range mounts {
		rowID := uint(mount.VolumeRecordID)
		if prior, ok := rows[mount.VolumeID]; ok && prior != rowID {
			return nil, errors.New("runtime volume restore identity conflicts with reserved volumes")
		}
		rows[mount.VolumeID] = rowID
	}
	return rows, nil
}

func runtimeVolumeRestoreWireVolumes(req *cubebox.RunCubeSandboxRequest, mounts []cubebox.RuntimeVolumeRestoreMount) (map[string]*cubebox.Volume, error) {
	volumes := make(map[string]*cubebox.Volume, len(mounts))
	for _, mount := range mounts {
		for _, volume := range req.GetVolumes() {
			if volume.GetName() != mount.VolumeID {
				continue
			}
			source := volume.GetVolumeSource()
			if _, duplicate := volumes[mount.VolumeID]; duplicate ||
				(source != nil && source.GetPluginVolume() == nil && !proto.Equal(source, &cubebox.VolumeSource{})) {
				return nil, errors.New("runtime volume restore requires a unique plugin volume declaration")
			}
			volumes[mount.VolumeID] = volume
		}
		if volumes[mount.VolumeID] == nil {
			return nil, errors.New("runtime volume restore has no plugin volume declaration")
		}
	}
	return volumes, nil
}
