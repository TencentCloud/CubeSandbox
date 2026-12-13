// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

// GlobalEgressSpec is the authoritative cluster-wide platform global egress
// policy specification, shared verbatim with pkgs/globalegress.
type GlobalEgressSpec = globalegress.Spec

// GlobalEgressReplaceRequest is the body of PUT /cluster/network/global-egress-policy.
// Every field is required: PUT performs a full replacement with optimistic
// concurrency control on Revision (returning 409 Conflict on mismatch).
type GlobalEgressReplaceRequest struct {
	Revision *int64 `json:"revision"`
	globalegress.SpecInput
}

// GlobalEgressPolicy is returned by GET and PUT /cluster/network/global-egress-policy.
type GlobalEgressPolicy struct {
	Spec      GlobalEgressSpec `json:"spec"`
	Revision  int64            `json:"revision"`
	UpdatedBy string           `json:"updated_by,omitempty"`
	UpdatedAt time.Time        `json:"updated_at"`
}
