// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

// ownerEpochFromAnnotations returns the ownership generation Master assigned
// to this sandbox. Malformed values are treated as "no epoch": a broken or
// old Master must never make the node allocate a surprising disk name.
func ownerEpochFromAnnotations(ann map[string]string) int64 {
	raw := strings.TrimSpace(ann[constants.MasterAnnotationOwnerEpoch])
	if raw == "" {
		return 0
	}
	epoch, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || epoch < 0 {
		return 0
	}
	return epoch
}
