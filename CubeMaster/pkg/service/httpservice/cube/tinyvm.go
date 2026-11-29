// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// unsupportedTinyVMCreateParam names the first create parameter the tinyvm
// runtime cannot honour, or "" when the request is supported.
//
// A tinyvm sandbox has no VM and no guest network: it is a SandFS attached to
// a pooled tinyVM for the duration of a command. Everything below assumes a
// VM the runtime can pause, attach volumes to, or egress-policy at the guest.
// Rejecting them here — after the template merge has filled the request in,
// before scheduling — turns a silent no-op into a clear 400.
func unsupportedTinyVMCreateParam(req *types.CreateCubeSandboxReq) string {
	if req == nil || !strings.EqualFold(strings.TrimSpace(req.RuntimeHandler), constants.RuntimeHandlerTinyVM) {
		return ""
	}
	if req.AutoPause || req.AutoResume {
		return "tinyvm sandboxes do not support auto_pause or auto_resume"
	}
	if len(req.Volumes) > 0 {
		return "tinyvm sandboxes do not support volume mounts"
	}
	if req.CubeNetworkConfig != nil {
		return "tinyvm sandboxes do not support a network egress policy"
	}
	for _, container := range req.Containers {
		if container != nil && len(container.VolumeMounts) > 0 {
			return "tinyvm sandboxes do not support volume mounts"
		}
	}
	return ""
}
