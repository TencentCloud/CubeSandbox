//go:build !linux

// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"context"
	"fmt"
)

func ReapProcessIdentity(ctx context.Context, id ProcessIdentity) error {
	return fmt.Errorf("runtime identity reaping requires Linux")
}
