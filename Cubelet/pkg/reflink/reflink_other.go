// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//go:build !linux

package reflink

import "os"

// CloneRange is unavailable off Linux.
func CloneRange(dst, src *os.File, dstOffset, length int64) error {
	return ErrUnsupported
}
