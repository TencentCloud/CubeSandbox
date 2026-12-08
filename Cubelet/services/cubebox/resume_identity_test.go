// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

func TestResolveResumeIdentityBeforeCrossNodePreparation(t *testing.T) {
	for _, desired := range []string{"", "existing-sandbox"} {
		t.Run(map[bool]string{true: "minted ID", false: "existing ID"}[desired == ""], func(t *testing.T) {
			req := resumeReplaceRequest(desired)
			if req.Annotations == nil {
				req.Annotations = map[string]string{}
			}
			req.Annotations[constants.MasterAnnotationSnapshotCrossNode] = "true"
			req.Annotations[constants.MasterAnnotationPauseSnapshotID] = "pause-original"
			id, err := resolveResumeSandboxID(req)
			if desired == "" {
				require.ErrorContains(t, err, "requires a desired sandbox id")
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, id, "resume locking and durable preparation must not be skipped")
			require.Equal(t, req.Annotations[constants.MasterAnnotationDesiredSandboxID], id)
			// The import's ID selection must reuse the identity already used by
			// the lock and journal, rather than minting a different one later.
			importID, err := ensureCrossNodeSandboxID(req)
			require.NoError(t, err)
			require.Equal(t, id, importID)
			again, err := resolveResumeSandboxID(req)
			require.NoError(t, err)
			require.Equal(t, id, again)
		})
	}
}

func TestResolveResumeIdentityRejectsUnsafeCrossNodeID(t *testing.T) {
	req := resumeReplaceRequest("../unsafe")
	req.Annotations[constants.MasterAnnotationSnapshotCrossNode] = "true"
	_, err := resolveResumeSandboxID(req)
	require.ErrorContains(t, err, "invalid desired sandbox id")
}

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
	require.ErrorContains(t, err, "requires a desired sandbox id")
	req.Annotations[constants.MasterAnnotationDesiredSandboxID] = "../unsafe"
	_, err = resolveResumeSandboxID(req)
	require.ErrorContains(t, err, "invalid desired sandbox id")
	req.Annotations[constants.MasterAnnotationDesiredSandboxID] = "sandbox"
	id, err := resolveResumeSandboxID(req)
	require.NoError(t, err)
	require.Equal(t, "sandbox", id)
}
