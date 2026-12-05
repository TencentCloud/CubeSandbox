// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtimevolume

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc"
)

type attachClient struct {
	cubebox.CubeboxMgrClient
	update func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error)
}

func (c attachClient) Update(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, _ ...grpc.CallOption) (*cubebox.UpdateCubeSandboxResponse, error) {
	return c.update(ctx, req)
}

func attachFixture() (sandbox.RuntimeAttachBinding, models.VolumeRecord, cubebox.RuntimeVolumeAttachResult) {
	binding := sandbox.RuntimeAttachBinding{
		RuntimeAttachRequest: sandbox.RuntimeAttachRequest{
			SandboxID: "sandbox", RequestID: "request", ExecutionID: "123456789:42",
			VolumeID: "volume", ContainerPath: "/data", Readonly: true,
		},
		VolumeRecordID: 7,
	}
	source := models.VolumeRecord{ID: 7, VolumeID: "volume", Driver: "test-driver", PrivateData: "private-source"}
	result := cubebox.RuntimeVolumeAttachResult{
		Binding: cubebox.RuntimeVolumeAttachBinding{
			SandboxID: "sandbox", RequestID: "request", ExecutionID: "123456789:42",
			VolumeID: "volume", VolumeRecordID: 7, ContainerPath: "/data", Readonly: true,
		},
		Outcome: "published",
	}
	return binding, source, result
}

func attachResponse(t *testing.T, result cubebox.RuntimeVolumeAttachResult) *cubebox.UpdateCubeSandboxResponse {
	t.Helper()
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	return &cubebox.UpdateCubeSandboxResponse{
		RequestID: "request", Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
		ExtInfo: map[string][]byte{
			cubebox.ExtRuntimeVolumeAttachResult: encoded,
			refcount.ExtInfoKey:                  []byte(`[{"volume_id":"volume","referenced":1}]`),
		},
	}
}

func TestDispatchRuntimeVolumeAttachPublished(t *testing.T) {
	binding, source, result := attachFixture()
	want := attachResponse(t, result)
	type contextKey struct{}
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), contextKey{}, "original"), time.Second)
	defer cancel()
	wantDeadline, _ := ctx.Deadline()
	client := attachClient{update: func(rpcCtx context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
		require.Equal(t, "original", rpcCtx.Value(contextKey{}))
		deadline, ok := rpcCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, wantDeadline, deadline)
		require.Equal(t, binding.RequestID, req.GetRequestID())
		require.Equal(t, binding.SandboxID, req.GetSandboxID())
		require.Equal(t, cubebox.RuntimeVolumeAttachAction, req.GetAnnotations()[constants.CubeAnnotationsUpdateAction])
		var input cubebox.RuntimeVolumeAttachRequest
		require.NoError(t, json.Unmarshal([]byte(req.GetAnnotations()[cubebox.AnnotationRuntimeVolumeAttach]), &input))
		require.Equal(t, result.Binding, input.Binding)
		require.Equal(t, source.Driver, input.Driver)
		require.Equal(t, source.PrivateData, input.PrivateData)
		return want, nil
	}}
	reply, err := dispatchRuntimeVolumeAttach(ctx, client, binding, source)
	require.NoError(t, err)
	require.Equal(t, binding, reply.Binding)
	require.Equal(t, sandbox.RuntimeAttachPublished, reply.Outcome)
	require.Equal(t, want.GetExtInfo(), reply.ExtInfo)
}

func TestDispatchRuntimeVolumeAttachNotStarted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*cubebox.UpdateCubeSandboxResponse)
		mismatch bool
		err      error
	}{
		{name: "verified rejection"},
		{name: "success contradicts rejection", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.Ret.RetCode = errorcode.ErrorCode_Success }},
		{name: "unknown ret", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.Ret.RetCode = errorcode.ErrorCode_Unknown }},
		{name: "missing proof", change: func(rsp *cubebox.UpdateCubeSandboxResponse) {
			delete(rsp.ExtInfo, cubebox.ExtRuntimeVolumeAttachResult)
		}},
		{name: "different request", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.RequestID = "other" }},
		{name: "different volume row", mismatch: true},
		{name: "references reported", change: func(rsp *cubebox.UpdateCubeSandboxResponse) {
			rsp.ExtInfo[refcount.ExtInfoKey] = []byte(`[{"volume_id":"volume","referenced":1}]`)
		}},
		{name: "empty reference key", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.ExtInfo[refcount.ExtInfoKey] = nil }},
		{name: "response with transport error", err: errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, source, result := attachFixture()
			result.Outcome = "not_started"
			if tc.mismatch {
				result.Binding.VolumeRecordID++
			}
			rsp := attachResponse(t, result)
			rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
			delete(rsp.ExtInfo, refcount.ExtInfoKey)
			if tc.change != nil {
				tc.change(rsp)
			}
			reply, err := dispatchRuntimeVolumeAttach(t.Context(), attachClient{update: func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
				return rsp, tc.err
			}}, binding, source)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else if tc.change != nil || tc.mismatch {
				require.ErrorIs(t, err, sandbox.ErrRuntimeAttachUnresolved)
			} else {
				require.NoError(t, err)
				require.Equal(t, sandbox.RuntimeAttachReply{Binding: binding, Outcome: sandbox.RuntimeAttachNotStarted, ExtInfo: rsp.ExtInfo}, reply)
				return
			}
			require.Equal(t, sandbox.RuntimeAttachReply{}, reply)
		})
	}
}

func TestDispatchRuntimeVolumeAttachRejectsUnverifiedReply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*cubebox.UpdateCubeSandboxResponse)
	}{
		{name: "missing ret", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.Ret = nil }},
		{name: "failed ret", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.Ret.RetCode = errorcode.ErrorCode_Unknown }},
		{name: "conflict ret with published", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.Ret.RetCode = errorcode.ErrorCode_Conflict }},
		{name: "different request", change: func(rsp *cubebox.UpdateCubeSandboxResponse) { rsp.RequestID = "other" }},
		{name: "missing result", change: func(rsp *cubebox.UpdateCubeSandboxResponse) {
			delete(rsp.ExtInfo, cubebox.ExtRuntimeVolumeAttachResult)
		}},
		{name: "invalid result", change: func(rsp *cubebox.UpdateCubeSandboxResponse) {
			rsp.ExtInfo[cubebox.ExtRuntimeVolumeAttachResult] = []byte("invalid")
		}},
		{name: "empty result", change: func(rsp *cubebox.UpdateCubeSandboxResponse) {
			rsp.ExtInfo[cubebox.ExtRuntimeVolumeAttachResult] = []byte("{}")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, source, result := attachFixture()
			rsp := attachResponse(t, result)
			tc.change(rsp)
			reply, err := dispatchRuntimeVolumeAttach(t.Context(), attachClient{update: func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
				return rsp, nil
			}}, binding, source)
			require.ErrorIs(t, err, sandbox.ErrRuntimeAttachUnresolved)
			require.Equal(t, sandbox.RuntimeAttachReply{}, reply)
		})
	}

	for _, tc := range []struct {
		name   string
		change func(*cubebox.RuntimeVolumeAttachResult)
	}{
		{name: "sandbox", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.SandboxID = "other" }},
		{name: "request", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.RequestID = "other" }},
		{name: "execution", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.ExecutionID = "other" }},
		{name: "volume", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.VolumeID = "other" }},
		{name: "row", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.VolumeRecordID++ }},
		{name: "path", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.ContainerPath = "/other" }},
		{name: "mode", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Binding.Readonly = false }},
		{name: "outcome", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Outcome = "pending" }},
		{name: "not started", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Outcome = "not_started" }},
		{name: "rolled back", change: func(result *cubebox.RuntimeVolumeAttachResult) { result.Outcome = "rolled_back" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, source, result := attachFixture()
			tc.change(&result)
			reply, err := dispatchRuntimeVolumeAttach(t.Context(), attachClient{update: func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
				return attachResponse(t, result), nil
			}}, binding, source)
			require.ErrorIs(t, err, sandbox.ErrRuntimeAttachUnresolved)
			require.Equal(t, sandbox.RuntimeAttachReply{}, reply)
		})
	}
}

func TestDispatchRuntimeVolumeAttachUnknownAndCanceledRPC(t *testing.T) {
	for _, tc := range []struct {
		name string
		rsp  bool
		err  error
	}{
		{name: "missing response"},
		{name: "rpc error", err: errors.New("lost reply")},
		{name: "response with rpc error", rsp: true, err: errors.New("lost reply")},
		{name: "canceled", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, source, result := attachFixture()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if errors.Is(tc.err, context.Canceled) {
				cancel()
			}
			reply, err := dispatchRuntimeVolumeAttach(ctx, attachClient{update: func(rpcCtx context.Context, _ *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
				if errors.Is(tc.err, context.Canceled) {
					require.ErrorIs(t, rpcCtx.Err(), context.Canceled)
				}
				if tc.rsp {
					return attachResponse(t, result), tc.err
				}
				return nil, tc.err
			}}, binding, source)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.ErrorIs(t, err, sandbox.ErrRuntimeAttachUnresolved)
			}
			require.Equal(t, sandbox.RuntimeAttachReply{}, reply)
		})
	}
}

func TestDispatchRuntimeVolumeAttachRejectsDifferentSource(t *testing.T) {
	for _, change := range []func(*models.VolumeRecord){
		func(source *models.VolumeRecord) { source.ID++ },
		func(source *models.VolumeRecord) { source.VolumeID = "other" },
	} {
		binding, source, _ := attachFixture()
		change(&source)
		reply, err := dispatchRuntimeVolumeAttach(t.Context(), attachClient{update: func(context.Context, *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
			t.Fatal("a different volume record must not be dispatched")
			return nil, nil
		}}, binding, source)
		require.ErrorIs(t, err, sandbox.ErrRuntimeAttachUnresolved)
		require.Equal(t, sandbox.RuntimeAttachReply{}, reply)
	}
}
