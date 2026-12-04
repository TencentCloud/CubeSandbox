// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package kernelcmdline

import (
	"strings"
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
	t.Run("allows allowlisted entries", func(t *testing.T) {
		require.NoError(t, ValidateUserParams(
			`["damon_reclaim.enabled=Y","page_reporting.page_reporting_order=6"]`))
	})

	t.Run("empty is fine", func(t *testing.T) {
		require.NoError(t, ValidateUserParams(""))
		require.NoError(t, ValidateUserParams("[]"))
	})

	t.Run("rejects non-allowlisted module", func(t *testing.T) {
		err := ValidateUserParams(`["init=/bin/sh"]`)
		require.Error(t, err)
	})

	t.Run("rejects embedded whitespace", func(t *testing.T) {
		err := ValidateUserParams(`["damon_reclaim.enabled=Y init=/bin/sh"]`)
		require.Error(t, err)
	})

	t.Run("rejects over-long list", func(t *testing.T) {
		raw := `["damon_reclaim.` + strings.Repeat("a", 1024) + `=Y"]`
		require.Error(t, ValidateUserParams(raw))
	})

	t.Run("rejects single-sided monitor region", func(t *testing.T) {
		require.Error(t, ValidateUserParams(`["damon_reclaim.monitor_region_start=4096"]`))
	})

	t.Run("rejects inverted monitor region", func(t *testing.T) {
		require.Error(t, ValidateUserParams(
			`["damon_reclaim.monitor_region_start=8192","damon_reclaim.monitor_region_end=4096"]`))
	})

	t.Run("rejects malformed json", func(t *testing.T) {
		require.Error(t, ValidateUserParams(`not-json`))
	})
}
