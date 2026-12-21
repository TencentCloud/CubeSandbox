// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package types

type SandboxProxyMap struct {
	HostID      string `json:"HostID,omitempty"`
	HostIP      string `json:"HostIP"`
	SandboxID   string `json:"SandboxID"`
	SandboxIP   string `json:"SandboxIP,omitempty"`
	SandboxPort string `json:"SandboxPort,omitempty"`

	// Name is the optional caller-specified stable routing name (issue #2005).
	// Empty when the sandbox was created without one. CubeMaster deletes the
	// name→sandbox_id Redis mapping on destroy only when it still points at
	// this sandbox; the hash field is the source CubeMaster reads to find the
	// name at teardown time.
	Name string `json:"Name,omitempty"`

	CreatedAt            string            `json:"CreatedAt,omitempty"`
	ContainerToHostPorts map[string]string `json:"ContainerToHostPorts,omitempty"`

	// AllowPublicTraffic gates the per-sandbox public URL: when false,
	// CubeProxy must reject any request that does not carry a matching
	// TrafficAccessToken header. Default true preserves the historical
	// "publicly reachable" behavior. Stored in Redis as the literal string
	// "true" / "false" so the Lua side can branch on it without typing
	// ambiguity.
	AllowPublicTraffic bool `json:"AllowPublicTraffic"`

	// TrafficAccessToken is the per-sandbox secret CubeProxy compares
	// against the e2b-traffic-access-token / cube-traffic-access-token
	// request headers. Generated only when AllowPublicTraffic=false; empty
	// otherwise. Lifecycle is bound to the sandbox — no rotation, cleared
	// when the proxy entry is deleted.
	TrafficAccessToken string `json:"TrafficAccessToken,omitempty"`

	// MaskRequestHost is the unexpanded per-sandbox Host authority template
	// CubeProxy applies to non-envd user-service requests.
	MaskRequestHost string `json:"MaskRequestHost,omitempty"`
}
