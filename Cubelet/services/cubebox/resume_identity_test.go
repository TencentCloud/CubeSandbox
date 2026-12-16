// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestOrdinaryCreateDoesNotAcquireResumeIdentity(t *testing.T) {
	id, err := resolveResumeSandboxID(resumeReplaceRequest("ordinary-create"))
	require.NoError(t, err)
	require.Empty(t, id)
}

func TestLocalPauseResumeRequiresExplicitIdentity(t *testing.T) {
	req := resumeReplaceRequest("")
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	req.Annotations[constants.MasterAnnotationPauseSnapshotID] = "pause-original"
	_, err := resolveResumeSandboxID(req)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_PreConditionFailed))
	req.Annotations[constants.MasterAnnotationDesiredSandboxID] = "../unsafe"
	_, err = resolveResumeSandboxID(req)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_InvalidParamFormat))
	req.Annotations[constants.MasterAnnotationDesiredSandboxID] = " sandbox "
	id, err := resolveResumeSandboxID(req)
	require.NoError(t, err)
	require.Equal(t, "sandbox", id)
}
