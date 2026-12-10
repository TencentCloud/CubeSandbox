// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package processlock owns process-local lifecycle locks for a sandbox.
// Create, pause, destroy and asynchronous GC cleanup must share the same
// registry: a cleanup that checks the store row without the lock can
// otherwise tear down a sandbox that a concurrent create/resume has just
// installed.
//
// This is deliberately process-local. CubeMaster/pkg/sandboxlock is the
// Redis-backed distributed lock used by the control plane and has different
// semantics.
package processlock

import "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"

// Locks serializes lifecycle operations for one sandbox across Cubelet
// services. The key is the sandbox ID.
var Locks = utils.NewResourceLocks()
