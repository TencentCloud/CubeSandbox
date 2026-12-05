// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandboxspec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// RuntimeVolumeMountsForCapture includes inherited devices from a full restore
// and mounts confirmed on this sandbox. Inherited mounts are already in its spec.
func RuntimeVolumeMountsForCapture(req *sandboxtypes.CreateCubeSandboxReq, additions []RuntimeVolumeMount) ([]RuntimeVolumeMount, error) {
	var inherited []RuntimeVolumeMount
	if req != nil {
		if raw, found := req.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts]; found {
			var err error
			inherited, err = decodeRuntimeVolumeMounts(&models.SandboxSpec{RuntimeVolumeMounts: &raw})
			if err != nil {
				return nil, fmt.Errorf("read inherited runtime volume mounts: %w", err)
			}
		}
	}
	var mounts []RuntimeVolumeMount
	for _, batch := range [][]RuntimeVolumeMount{inherited, additions} {
		for _, mount := range batch {
			if err := mount.validate(); err != nil {
				return nil, err
			}
			if strings.ContainsRune(mount.VolumeID, 0) || strings.ContainsRune(mount.ContainerPath, 0) {
				return nil, errors.New("runtime volume mount contains NUL")
			}
			duplicate := false
			for _, previous := range mounts {
				if previous == mount {
					duplicate = true
					break
				}
				if previous.VolumeID == mount.VolumeID || previous.ContainerPath == mount.ContainerPath ||
					strings.HasPrefix(previous.ContainerPath, mount.ContainerPath+"/") || strings.HasPrefix(mount.ContainerPath, previous.ContainerPath+"/") {
					return nil, errors.New("conflicting runtime volume capture mounts")
				}
			}
			if !duplicate {
				mounts = append(mounts, mount)
			}
		}
	}
	return mounts, nil
}
