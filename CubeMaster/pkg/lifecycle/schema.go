// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package lifecycle stores the authoritative idle policies used by CubeMaster.
package lifecycle

import "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"

// MetaKey maps sandbox IDs to JSON-encoded SandboxLifecycleMeta snapshots.
var MetaKey = rediskey.SandboxLifecycleMeta()

type SandboxLifecycleMeta struct {
	SandboxID    string `json:"sandbox_id"`
	PolicyID     string `json:"policy_id,omitempty"`
	TemplateID   string `json:"template_id,omitempty"`
	HostID       string `json:"host_id,omitempty"`
	HostIP       string `json:"host_ip,omitempty"`
	InstanceType string `json:"instance_type,omitempty"`
	// *int so nil (legacy absent) ≠ explicit 0. See docs/guide/lifecycle.md.
	TimeoutSeconds *int `json:"timeout_seconds,omitempty"`
	AutoPause      bool `json:"auto_pause,omitempty"`
	AutoResume     bool `json:"auto_resume,omitempty"`
	// CreatedAt is the Unix millisecond timestamp of the current timeout window.
	CreatedAt int64 `json:"created_at,omitempty"`
	// EndAt is a projected deadline in Unix milliseconds, not execution authority.
	EndAt int64 `json:"end_at,omitempty"`
}
