// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

const (
	// MaxGlobalEgressEntries caps user-configured deny_out and allow_out lists.
	MaxGlobalEgressEntries = globalegress.MaxUserEntries

	GlobalEgressSourceBootstrap = globalegress.SourceBootstrap
	GlobalEgressSourceRuntime   = globalegress.SourceRuntime
)

// GlobalEgressSpec is the authoritative cluster-wide platform global egress
// policy specification, shared verbatim with pkgs/globalegress.
type GlobalEgressSpec = globalegress.Spec

// DefaultGlobalEgressDenyOut returns a fresh copy of the default deny_out list
// (RFC 6890 non-global IPv4 ranges).
func DefaultGlobalEgressDenyOut() []string {
	return globalegress.DefaultSpec().DenyOut
}

// DefaultGlobalEgressSpec returns the default fail-closed platform policy.
func DefaultGlobalEgressSpec() GlobalEgressSpec {
	return globalegress.DefaultSpec()
}

// GlobalEgressBootstrapConfig carries install-time defaults from CubeOps
// config / env vars. Nil pointer fields fall back to built-in defaults.
type GlobalEgressBootstrapConfig struct {
	Enabled             *bool     `yaml:"enabled" json:"enabled,omitempty"`
	DenyOut             *[]string `yaml:"deny_out" json:"deny_out,omitempty"`
	AllowOut            []string  `yaml:"allow_out" json:"allow_out,omitempty"`
	AutoAllowDefaultDNS *bool     `yaml:"auto_allow_default_dns" json:"auto_allow_default_dns,omitempty"`
	AutoDenyNodeLocal   *bool     `yaml:"auto_deny_node_local" json:"auto_deny_node_local,omitempty"`
}

// GlobalEgressReplaceRequest is the body of PUT /cluster/network/global-egress-policy.
// Nil pointer fields preserve the current stored value. When Revision is set,
// the update fails with 409 Conflict if the stored revision has advanced.
type GlobalEgressReplaceRequest struct {
	Revision            *int64    `json:"revision,omitempty"`
	Enabled             *bool     `json:"enabled,omitempty"`
	DenyOut             *[]string `json:"deny_out"`
	AllowOut            *[]string `json:"allow_out"`
	AutoAllowDefaultDNS *bool     `json:"auto_allow_default_dns,omitempty"`
	AutoDenyNodeLocal   *bool     `json:"auto_deny_node_local,omitempty"`
}

// GlobalEgressNodeStatus summarizes a single node's convergence against the
// cluster global egress policy revision.
type GlobalEgressNodeStatus struct {
	NodeID          string `json:"node_id"`
	HostIP          string `json:"host_ip"`
	Status          string `json:"status"` // synced | drifted | unknown
	AppliedRevision int64  `json:"applied_revision"`
	DenyCount       int    `json:"deny_count"`
	AllowCount      int    `json:"allow_count"`
	LastError       string `json:"last_error,omitempty"`
}

// GlobalEgressView is returned by GET and PUT /cluster/network/global-egress-policy.
type GlobalEgressView struct {
	Spec         GlobalEgressSpec         `json:"spec"`
	Revision     int64                    `json:"revision"`
	Source       string                   `json:"source"`
	UpdatedBy    string                   `json:"updated_by,omitempty"`
	UpdatedAt    time.Time                `json:"updated_at"`
	SyncedCount  int                      `json:"synced_count"`
	DriftedCount int                      `json:"drifted_count"`
	UnknownCount int                      `json:"unknown_count"`
	Nodes        []GlobalEgressNodeStatus `json:"nodes"`
}

// OpsAgentGlobalEgressSpecResponse is returned by GET /internal/v1/ops-agent/nodes/:id/global-egress.
type OpsAgentGlobalEgressSpecResponse struct {
	Managed  bool              `json:"managed"`
	Revision int64             `json:"revision"`
	Spec     *GlobalEgressSpec `json:"spec,omitempty"`
}

// NormalizeGlobalEgressSpec validates and canonicalizes a policy spec.
func NormalizeGlobalEgressSpec(in GlobalEgressSpec) (GlobalEgressSpec, error) {
	return globalegress.NormalizeSpec(in)
}
