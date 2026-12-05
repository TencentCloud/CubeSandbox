// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package runtimevolume connects Master's runtime-volume admission and
// settlement to the Cubelet Update RPC.
package runtimevolume

import (
	"context"
	"encoding/json"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func dispatchRuntimeVolumeAttachOnNode(ctx context.Context, binding sandbox.RuntimeAttachBinding, source models.VolumeRecord, hostIP string) (sandbox.RuntimeAttachReply, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, cubelet.GetCubeletAddr(hostIP))
	if err != nil {
		// No Update RPC has been sent; this attempt cannot publish a mount.
		return sandbox.RuntimeAttachReply{Binding: binding, Outcome: sandbox.RuntimeAttachNotStarted}, nil
	}
	defer conn.Close()
	return dispatchRuntimeVolumeAttach(ctx, cubebox.NewCubeboxMgrClient(conn.Value()), binding, source)
}

func dispatchRuntimeVolumeAttach(ctx context.Context, client cubebox.CubeboxMgrClient, binding sandbox.RuntimeAttachBinding, source models.VolumeRecord) (sandbox.RuntimeAttachReply, error) {
	if source.ID != binding.VolumeRecordID || source.VolumeID != binding.VolumeID {
		return sandbox.RuntimeAttachReply{}, sandbox.ErrRuntimeAttachUnresolved
	}
	wireBinding := cubebox.RuntimeVolumeAttachBinding{
		SandboxID: binding.SandboxID, RequestID: binding.RequestID, ExecutionID: binding.ExecutionID,
		VolumeID: binding.VolumeID, VolumeRecordID: uint64(binding.VolumeRecordID),
		ContainerPath: binding.ContainerPath, Readonly: binding.Readonly,
	}
	input, err := json.Marshal(cubebox.RuntimeVolumeAttachRequest{
		Binding: wireBinding, Driver: source.Driver, PrivateData: source.PrivateData,
	})
	if err != nil {
		return sandbox.RuntimeAttachReply{}, err
	}
	rsp, err := client.Update(telemetry.InjectGRPC(ctx), &cubebox.UpdateCubeSandboxRequest{
		RequestID: binding.RequestID,
		SandboxID: binding.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction: cubebox.RuntimeVolumeAttachAction,
			cubebox.AnnotationRuntimeVolumeAttach: string(input),
		},
	})
	if err != nil {
		return sandbox.RuntimeAttachReply{}, err
	}
	if rsp == nil || rsp.GetRet() == nil || rsp.GetRequestID() != binding.RequestID {
		return sandbox.RuntimeAttachReply{}, sandbox.ErrRuntimeAttachUnresolved
	}
	var result cubebox.RuntimeVolumeAttachResult
	if err := json.Unmarshal(rsp.GetExtInfo()[cubebox.ExtRuntimeVolumeAttachResult], &result); err != nil || result.Binding != wireBinding {
		return sandbox.RuntimeAttachReply{}, sandbox.ErrRuntimeAttachUnresolved
	}
	var outcome sandbox.RuntimeAttachOutcome
	switch {
	case rsp.GetRet().GetRetCode() == errorcode.ErrorCode_Success && result.Outcome == "published":
		outcome = sandbox.RuntimeAttachPublished
	case rsp.GetRet().GetRetCode() == errorcode.ErrorCode_Conflict && result.Outcome == "not_started":
		if _, reported := rsp.GetExtInfo()[refcount.ExtInfoKey]; reported {
			return sandbox.RuntimeAttachReply{}, sandbox.ErrRuntimeAttachUnresolved
		}
		outcome = sandbox.RuntimeAttachNotStarted
	default:
		return sandbox.RuntimeAttachReply{}, sandbox.ErrRuntimeAttachUnresolved
	}
	return sandbox.RuntimeAttachReply{
		Binding: binding, Outcome: outcome, ExtInfo: rsp.GetExtInfo(),
	}, nil
}
