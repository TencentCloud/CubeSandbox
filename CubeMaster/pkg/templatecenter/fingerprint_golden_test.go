// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// goldenV090Fingerprint is the fingerprint buildTemplateSpecFingerprintWithEnvdSHA
// produced for goldenV090Request before the rootfs format field existed,
// computed at the v0.9.0 merge-base commit (2e20c5e3): a disposable
// `git worktree add --detach <scratch path> 2e20c5e3` was created outside
// this worktree, a throwaway test there called the exported
// BuildTemplateSpecFingerprintWithEnvdSHA with the exact request below and
// printed the hex digest, and the worktree was removed afterward. This test
// is the regression anchor that the rootfs-format-aware fingerprint builder
// must keep producing byte-identical output for a request that names no
// format: an ext4 request computed on the current branch must still equal
// this pinned value.
const goldenV090Fingerprint = "05da28aadc3d7fc4a974f056070ed47aefdc33c88b01aed41278c2cc0fe7b279"

func goldenV090Request() *types.CreateTemplateFromImageReq {
	return &types.CreateTemplateFromImageReq{
		Request:        &types.Request{RequestID: "req-golden"},
		SourceImageRef: "registry.example.com/golden:v1",
		InstanceType:   "cubebox",
	}
}

func TestFingerprintMatchesV090GoldenValue(t *testing.T) {
	req := goldenV090Request()
	got := BuildTemplateSpecFingerprintWithEnvdSHA(req, "sha256:0000000000000000000000000000000000000000000000000000000000abcd", "", "")
	if got != goldenV090Fingerprint {
		t.Fatalf("fingerprint = %s, want the pinned v0.9.0 golden value %s (an ext4 request must keep its pre-format fingerprint byte-identical)", got, goldenV090Fingerprint)
	}
}
