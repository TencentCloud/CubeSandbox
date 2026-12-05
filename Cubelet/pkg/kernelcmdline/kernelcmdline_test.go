// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package kernelcmdline

import (
	"testing"

	jsoniter "github.com/json-iterator/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

func TestMergeAnnotation(t *testing.T) {
	t.Run("non-kernel key overwrites", func(t *testing.T) {
		dst := map[string]string{"other": "old"}
		require.NoError(t, MergeAnnotation(dst, "other", "new"))
		assert.Equal(t, "new", dst["other"])
	})

	t.Run("kernel key unions", func(t *testing.T) {
		dst := map[string]string{
			constants.AnnotationVMKernelCmdlineAppend: `["video=vfb:enable,720x1280M-32@60"]`,
		}
		require.NoError(t, MergeAnnotation(dst, constants.AnnotationVMKernelCmdlineAppend,
			`["damon_reclaim.enabled=Y"]`))
		assert.JSONEq(t,
			`["video=vfb:enable,720x1280M-32@60","damon_reclaim.enabled=Y"]`,
			dst[constants.AnnotationVMKernelCmdlineAppend])
	})

	t.Run("order independent for distinct keys", func(t *testing.T) {
		video := `["video=vfb:enable,720x1280M-32@60"]`
		damon := `["damon_reclaim.enabled=Y"]`
		forward := map[string]string{}
		require.NoError(t, MergeAnnotation(forward, constants.AnnotationVMKernelCmdlineAppend, video))
		require.NoError(t, MergeAnnotation(forward, constants.AnnotationVMKernelCmdlineAppend, damon))

		reverse := map[string]string{}
		require.NoError(t, MergeAnnotation(reverse, constants.AnnotationVMKernelCmdlineAppend, damon))
		require.NoError(t, MergeAnnotation(reverse, constants.AnnotationVMKernelCmdlineAppend, video))

		var forwardParams, reverseParams []string
		require.NoError(t, jsoniter.Unmarshal(
			[]byte(forward[constants.AnnotationVMKernelCmdlineAppend]), &forwardParams))
		require.NoError(t, jsoniter.Unmarshal(
			[]byte(reverse[constants.AnnotationVMKernelCmdlineAppend]), &reverseParams))
		assert.ElementsMatch(t, forwardParams, reverseParams)
	})
}

func TestValidateUserParams(t *testing.T) {
	// The full rule matrix lives in pkgs/kernelcmdline; this only guards the
	// Cubelet wall (delegation + rejection of a user-supplied value).
	require.NoError(t, ValidateUserParams(
		`["damon_reclaim.enabled=Y","page_reporting.page_reporting_order=6"]`))
	require.Error(t, ValidateUserParams(`["init=/bin/sh"]`))
}
