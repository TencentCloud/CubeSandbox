// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package sandboxlock owns the process-wide lifecycle lock registry for a
// sandbox. Create, pause, destroy and asynchronous GC cleanup must share the
// same registry: a cleanup that checks the store row without the lock can
// otherwise tear down a sandbox that a concurrent resume has just installed.
package sandboxlock

import "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"

// Locks serializes lifecycle operations for one sandbox across Cubelet
// services. The key is the sandbox ID.
var Locks = utils.NewResourceLocks()
