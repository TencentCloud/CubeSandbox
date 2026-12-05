// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"fmt"
	"net"
	"path/filepath"

	"github.com/containerd/ttrpc"
	shimextv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
)

func runtimeVolumeShimSocket(containerID string) (string, error) {
	if err := pathutil.ValidateSafeID(containerID); err != nil {
		return "", fmt.Errorf("invalid shim extension container ID: %w", err)
	}
	return filepath.Join("/run/vc/vm", containerID, "shim-ext.sock"), nil
}

func dialRuntimeVolumeShim(ctx context.Context, containerID string) (*ttrpc.Client, error) {
	address, err := runtimeVolumeShimSocket(containerID)
	if err != nil {
		return nil, err
	}
	return dialRuntimeVolumeShimSocket(ctx, address)
}

func dialRuntimeVolumeShimSocket(ctx context.Context, address string) (*ttrpc.Client, error) {
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", address)
	if err != nil {
		return nil, fmt.Errorf("dial shim extension: %w", err)
	}
	return ttrpc.NewClient(connection), nil
}

func publishRuntimeVolume(ctx context.Context, client *ttrpc.Client, backend *storage.PluginVolumeBackendInfo, mount runtimeVolumeMount) error {
	_, err := shimextv1.NewShimExtServiceClient(client).HotplugVirtioFs(ctx, &shimextv1.HotplugVirtioFsRequest{
		Tag:       backend.VolumeID,
		SharedDir: backend.BindPath,
		MountPath: mount.containerPath,
		ReadOnly:  mount.readOnly,
	})
	return err
}
