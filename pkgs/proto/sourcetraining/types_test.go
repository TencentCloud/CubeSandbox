// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sourcetraining

import "testing"

func TestValidSource(t *testing.T) {
	for _, id := range []string{"tpl-a", "tpl-team-prod", "tpl-1A-2b"} {
		if !ValidSource(id) {
			t.Errorf("rejected source %q", id)
		}
	}
	for _, id := range []string{"", "team-prod", "tpl-", "tpl-team-", "tpl--team", "tpl-a--b", "tpl-a/b", "tpl-a\\b", "tpl-..", "tpl-a b", "tpl-a\n"} {
		if ValidSource(id) {
			t.Errorf("accepted source %q", id)
		}
	}
}
