// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtimevolume

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

var (
	ErrNodeUnavailable   = errors.New("sandbox node is unavailable")
	ErrAttachUnsupported = errors.New("sandbox does not support runtime volume attach")
)

// AttachRequest contains only caller-owned fields. SandboxID is the full ID;
// RequestID must be reused with identical parameters when retrying a request.
type AttachRequest struct {
	RequestID     string `json:"requestID"`
	SandboxID     string `json:"sandbox_id"`
	VolumeID      string `json:"volume_id"`
	ContainerPath string `json:"container_path"`
	Readonly      bool   `json:"readonly"`
}

// Attach resolves the destination internally, after durable request replay and
// while holding Master's sandbox lifecycle lock. Cubelet rechecks the selected
// execution under its own lifecycle lock before preparing the volume.
func Attach(ctx context.Context, input AttachRequest) error {
	if !sandboxid.IsFullID(input.SandboxID) {
		return fmt.Errorf("%w: sandbox_id must be a full sandbox ID", sandbox.ErrRuntimeAttachInvalidRequest)
	}
	req := sandbox.RuntimeAttachRequest{
		SandboxID: strings.ToLower(input.SandboxID), RequestID: input.RequestID,
		VolumeID: input.VolumeID, ContainerPath: input.ContainerPath, Readonly: input.Readonly,
	}
	var hostIP string
	return sandbox.AttachRuntimeVolumeWithResolver(ctx, req, templatecenter.EnsureNoActiveSnapshotJobInTx,
		func(ctx context.Context) (string, error) {
			var executionID string
			var err error
			hostIP, executionID, err = resolveRuntimeVolumeExecution(ctx, req.SandboxID)
			return executionID, err
		},
		func(ctx context.Context, binding sandbox.RuntimeAttachBinding, source models.VolumeRecord) (sandbox.RuntimeAttachReply, error) {
			return dispatchRuntimeVolumeAttachOnNode(ctx, binding, source, hostIP)
		})
}

func resolveRuntimeVolumeExecution(ctx context.Context, sandboxID string) (string, string, error) {
	hostIP, routed := sandbox.SandboxHostIPAuthoritative(ctx, sandboxID)
	if !routed || hostIP == "" {
		return "", "", ErrNodeUnavailable
	}
	n, ok := localcache.GetNodesByIp(hostIP)
	if !ok || n == nil || !n.Healthy {
		return "", "", ErrNodeUnavailable
	}
	conn, err := grpcconn.GetWorkerConn(ctx, cubelet.GetCubeletAddr(hostIP))
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrNodeUnavailable, err)
	}
	defer conn.Close()
	rsp, err := cubebox.NewCubeboxMgrClient(conn.Value()).List(telemetry.InjectGRPC(ctx), &cubebox.ListCubeSandboxRequest{Id: &sandboxID})
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrNodeUnavailable, err)
	}
	executionID, err := runtimeVolumeExecutionID(sandboxID, rsp)
	return hostIP, executionID, err
}

func runtimeVolumeExecutionID(sandboxID string, rsp *cubebox.ListCubeSandboxResponse) (string, error) {
	if rsp == nil {
		return "", ErrNodeUnavailable
	}
	if len(rsp.GetItems()) == 0 {
		return "", sandboxid.ErrNotFound
	}
	if len(rsp.GetItems()) != 1 || rsp.GetItems()[0].GetId() != sandboxID {
		return "", ErrNodeUnavailable
	}
	item := rsp.GetItems()[0]
	if len(item.GetContainers()) != 1 || item.GetContainers()[0].GetId() == "" ||
		item.GetContainers()[0].GetState() != cubebox.ContainerState_CONTAINER_RUNNING || item.GetExecutionId() == "" {
		return "", ErrAttachUnsupported
	}
	return item.GetExecutionId(), nil
}
