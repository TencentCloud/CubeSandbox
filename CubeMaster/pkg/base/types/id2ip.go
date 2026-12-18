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

	// EnvdAccessToken stores the per-sandbox envd access token value
	// (provisioned via the create-time /init call; envd enforces it against
	// X-Access-Token). CubeMaster persists the value in the proxy route so
	// evacuation replays can reuse the same token and paused-route wakes can
	// compare X-Access-Token against it; CubeProxy itself only checks that
	// the field is non-empty to exempt envd traffic on port 49983 from the
	// TrafficAccessToken gate. Empty for public sandboxes and for legacy
	// private entries written before envd token provisioning existed, which
	// keeps those envd routes gated by the traffic token (fail closed).
	EnvdAccessToken string `json:"EnvdAccessToken,omitempty"`

	// MaskRequestHost is the unexpanded per-sandbox Host authority template
	// CubeProxy applies to non-envd user-service requests.
	MaskRequestHost string `json:"MaskRequestHost,omitempty"`
}
