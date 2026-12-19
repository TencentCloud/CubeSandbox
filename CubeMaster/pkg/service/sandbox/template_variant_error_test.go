// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestNoCompatibleVariantErrorMessage(t *testing.T) {
	noCompat := &NoCompatibleVariantError{
		TemplateID:       "tpl-a",
		NodeID:           "n1",
		TargetKernel:     "6.8.0-155-generic",
		RequestedVariant: "tpl-a-hf1-new",
		ReadyVariants: []ReadyVariant{
			{VariantID: "tpl-a-hf1-old", KernelRelease: "6.8.0-147-generic"},
			{VariantID: "tpl-a-hf1-legacy"},
		},
	}
	msg := noCompat.Error()
	assert.Contains(t, msg, "template tpl-a has no variant compatible with node n1")
	assert.Contains(t, msg, "node now runs kernel 6.8.0-155-generic")
	assert.Contains(t, msg, "requires variant tpl-a-hf1-new")
	assert.Contains(t, msg, "tpl-a-hf1-old (built for kernel 6.8.0-147-generic)")
	assert.Contains(t, msg, "tpl-a-hf1-legacy (origin host facts unknown)")
	assert.Contains(t, msg, "template redo")
	assert.True(t, errors.Is(noCompat, ErrTemplateHasNoReadyReplica))

	incomplete := &NoCompatibleVariantError{
		TemplateID:      "tpl-a",
		NodeID:          "n1",
		FactsIncomplete: true,
	}
	assert.Contains(t, incomplete.Error(), "host facts are incomplete")
	assert.True(t, errors.Is(incomplete, ErrTemplateHasNoReadyReplica))

	empty := &NoCompatibleVariantError{TemplateID: "tpl-a", NodeID: "n1"}
	assert.Contains(t, empty.Error(), "no READY variant is recorded")
}

func bindNoCompatRequest() *cubeboxv1.RunCubeSandboxRequest {
	return &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.CubeAnnotationStorageBackend:           "jfs",
		constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-a",
		constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
	}}
}

func TestBindJFSTemplateVariantSurfacesNoCompatibleVariantDetail(t *testing.T) {
	SetJFSTemplateVariantResolver(nil)
	t.Cleanup(func() { SetJFSTemplateVariantResolver(nil) })
	host := &node.Node{
		InsID: "n1",
		HostFacts: &node.HostFacts{
			CPUIDHash:         "sha256:cpu",
			HostKernelRelease: "6.8.0-155-generic",
		},
	}
	noCompat := &NoCompatibleVariantError{
		TemplateID:       "tpl-a",
		NodeID:           "n1",
		TargetKernel:     "6.8.0-155-generic",
		RequestedVariant: "tpl-a-hf1-new",
		ReadyVariants:    []ReadyVariant{{VariantID: "tpl-a-hf1-old", KernelRelease: "6.8.0-147-generic"}},
	}
	c := &createSandboxContext{
		selectHost: host,
		cubeletReq: bindNoCompatRequest(),
	}
	SetJFSTemplateVariantResolver(func(_ context.Context, _ string, _ *node.Node) (string, error) {
		return "", noCompat
	})
	err := c.bindJFSTemplateVariant()
	require.Error(t, err)
	// The typed message is surfaced verbatim, without the generic
	// "has no ready variant" prefix on top of it. The ret-wrapped error
	// intentionally does not preserve the unwrap chain (callers read it
	// through ret.FromError); the sentinel stays reachable only on the
	// resolver-side error inside bind, which the rootfs-only fallback uses.
	assert.Equal(t, noCompat.Error(), err.Error())
}

func TestBindJFSTemplateVariantRootfsOnlyFallsBackPastNoCompatibleVariant(t *testing.T) {
	SetJFSTemplateVariantResolver(nil)
	t.Cleanup(func() { SetJFSTemplateVariantResolver(nil) })
	host := &node.Node{
		InsID: "n1",
		HostFacts: &node.HostFacts{
			CPUIDHash:         "sha256:cpu",
			HostKernelRelease: "6.8.0-155-generic",
		},
	}
	noCompat := &NoCompatibleVariantError{
		TemplateID:       "tpl-a",
		NodeID:           "n1",
		TargetKernel:     "6.8.0-155-generic",
		RequestedVariant: "tpl-a-hf1-new",
		ReadyVariants:    []ReadyVariant{{VariantID: "tpl-a-hf1-old", KernelRelease: "6.8.0-147-generic"}},
	}
	req := bindNoCompatRequest()
	req.Annotations[constants.CubeAnnotationRestoreRootfsOnly] = "true"
	c := &createSandboxContext{selectHost: host, cubeletReq: req}
	calls := 0
	SetJFSTemplateVariantResolver(func(_ context.Context, _ string, target *node.Node) (string, error) {
		calls++
		if target != nil {
			return "", noCompat
		}
		return "tpl-a-hf1-old", nil
	})
	assert.NoError(t, c.bindJFSTemplateVariant())
	assert.Equal(t, 2, calls)
	assert.Equal(t, "tpl-a-hf1-old", c.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID])
}

func TestSchedulingFailureMessagePrefersVariantBindDetail(t *testing.T) {
	noRes, _ := ret.FromError(ret.Err(errorcode.ErrorCode_SelectNodesNoRes, "no more resource"))

	t.Run("no eliminations keeps generic message", func(t *testing.T) {
		c := &createSandboxContext{}
		assert.Equal(t, "no more resource", c.schedulingFailureMessage(noRes))
	})

	t.Run("bind-only eliminations name the mismatch", func(t *testing.T) {
		c := &createSandboxContext{}
		bindErr := ret.Errorf(errorcode.ErrorCode_SelectNodesFailed, "%v", &NoCompatibleVariantError{
			TemplateID:       "tpl-a",
			NodeID:           "n1",
			TargetKernel:     "6.8.0-155-generic",
			RequestedVariant: "tpl-a-hf1-new",
			ReadyVariants:    []ReadyVariant{{VariantID: "tpl-a-hf1-old", KernelRelease: "6.8.0-147-generic"}},
		})
		c.eliminateSelectedHost(bindErr)
		msg := c.schedulingFailureMessage(noRes)
		assert.True(t, strings.HasPrefix(msg, "no more resource: "))
		assert.Contains(t, msg, "template tpl-a has no variant compatible with node n1")
		assert.Contains(t, msg, "tpl-a-hf1-old")
	})

	t.Run("mixed eliminations keep generic message", func(t *testing.T) {
		c := &createSandboxContext{}
		c.eliminateSelectedHost(ret.Errorf(errorcode.ErrorCode_SelectNodesFailed, "resolver is not initialized"))
		c.eliminateSelectedHost(nil)
		assert.Equal(t, "no more resource", c.schedulingFailureMessage(noRes))
	})

	t.Run("other failure codes keep their message", func(t *testing.T) {
		c := &createSandboxContext{}
		bindErr := ret.Errorf(errorcode.ErrorCode_SelectNodesFailed, "variant mismatch detail")
		c.eliminateSelectedHost(bindErr)
		other, _ := ret.FromError(ret.Err(errorcode.ErrorCode_SelectNodesFailed, "other failure"))
		assert.Equal(t, "other failure", c.schedulingFailureMessage(other))
	})
}
