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
