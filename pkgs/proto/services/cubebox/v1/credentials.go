// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import "google.golang.org/protobuf/proto"

// CloneCredentials keeps policy replacements independent of prior snapshots.
func CloneCredentials(in []*AgentCredential) []*AgentCredential {
	if len(in) == 0 {
		return nil
	}
	out := make([]*AgentCredential, len(in))
	for i, c := range in {
		out[i] = proto.CloneOf(c)
	}
	return out
}

// RedactNetworkCredentials removes dynamic bindings and static injections
// from a cloned request. The original is still required to program egress.
func RedactNetworkCredentials(cfg *CubeNetworkConfig) {
	if cfg == nil {
		return
	}
	cfg.Credentials = nil
	for _, rule := range cfg.Rules {
		if action := rule.GetAction(); action != nil {
			action.Inject = nil
		}
	}
}
