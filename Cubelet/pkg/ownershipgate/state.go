// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package ownershipgate publishes the startup ownership-reconciliation result
// as a node condition; CubeOps reads it before re-enabling scheduling. A stale
// value can only delay a manual recovery.
package ownershipgate

import "sync/atomic"

var reconciled atomic.Bool

// SetReconciled records whether every sandbox found at startup has an
// ownership verdict from CubeMaster.
func SetReconciled(v bool) { reconciled.Store(v) }

// Reconciled reports the last recorded verdict.
func Reconciled() bool { return reconciled.Load() }
