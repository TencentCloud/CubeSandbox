// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/status"
)

// List has no Ret envelope; pending cleanup is carried in gRPC status details.
func unwrapCubeletListError(err error) error {
	for _, detail := range status.Convert(err).Details() {
		if r, ok := detail.(*cubeleterrorcode.Ret); ok && r.GetRetCode() == cubeleterrorcode.ErrorCode_ResumeRollbackPending {
			return ret.Err(errorcode.MasterCode(r.GetRetCode()), r.GetRetMsg())
		}
	}
	return err
}

func rollbackPendingStatus(err error) *ret.Status {
	if st, ok := ret.FromError(err); ok && st.Code() == errorcode.MasterCode(cubeleterrorcode.ErrorCode_ResumeRollbackPending) {
		return st
	}
	return nil
}

func setRollbackPending(dst *types.Ret, err error) bool {
	st := rollbackPendingStatus(err)
	if st == nil {
		return false
	}
	dst.RetCode, dst.RetMsg = int(st.Code()), st.Message()
	return true
}
