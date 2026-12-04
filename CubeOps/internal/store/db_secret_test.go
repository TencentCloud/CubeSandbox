// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
	"testing"
)

func TestRequireSecretRejectsEmpty(t *testing.T) {
	if err := requireSecret(""); err == nil {
		t.Error("requireSecret(\"\") = nil, want an error")
	} else if !strings.Contains(err.Error(), "empty secret") {
		t.Errorf("requireSecret(\"\") error = %q, want it to mention the empty secret", err)
	}
}

func TestRequireSecretAcceptsNonEmpty(t *testing.T) {
	if err := requireSecret("a-valid-secret"); err != nil {
		t.Errorf("requireSecret(non-empty) = %v, want nil", err)
	}
}
