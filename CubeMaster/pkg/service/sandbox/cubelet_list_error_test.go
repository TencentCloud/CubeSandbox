// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestUnwrapCubeletListError(t *testing.T) {
	st, err := status.New(codes.Unavailable, "cleanup pending").WithDetails(&cubeleterrorcode.Ret{
		RetCode: cubeleterrorcode.ErrorCode_ResumeRollbackPending, RetMsg: "resume cleanup pending",
	})
	require.NoError(t, err)
	decoded := unwrapCubeletListError(status.FromProto(st.Proto()).Err())
	var dst types.Ret
	require.True(t, setRollbackPending(&dst, decoded))
	require.Equal(t, int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_ResumeRollbackPending)), dst.RetCode)
	require.Equal(t, "resume cleanup pending", dst.RetMsg)
	transport := errors.New("connection failed")
	require.False(t, setRollbackPending(&dst, transport))
	require.Same(t, transport, unwrapCubeletListError(transport))
	require.NoError(t, unwrapCubeletListError(nil))
}
