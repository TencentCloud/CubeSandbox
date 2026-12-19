// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cubebox

// Dedicated actions make older nodes reject guarded reclamation instead of
// silently ignoring a guard annotation on an ordinary delete or pause.
const (
	UpdateActionIdleDestroy = "idle_destroy"
	UpdateActionIdlePause   = "idle_pause"
	// ExtIdleActionNotStarted is only returned before any runtime side effect.
	ExtIdleActionNotStarted = "idle_action_not_started"
)
