// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"

// RedactForLog returns a detached log-safe copy of cb with OriginalRequest
// omitted, plugin volume private state stripped from Metadata.Annotations,
// and egress inject secrets masked in CubeNetworkConfig.
// The original CubeBox is never mutated.
func (cb *CubeBox) RedactForLog() *CubeBox {
	if cb == nil {
		return nil
	}
	out := cb.deepCopy(false)
	cubebox.RedactPluginVolumeAnnotations(out.Metadata.Annotations)
	cubebox.RedactCubeNetworkConfig(out.CubeNetworkConfig)
	return out
}
