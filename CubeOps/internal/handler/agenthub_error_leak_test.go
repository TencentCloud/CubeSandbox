// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Guards against writing internal error details into 500 bodies.
var (
	direct500   = regexp.MustCompile(`WriteError\(c, http\.StatusInternalServerError`)
	leakPattern = regexp.MustCompile(`http\.StatusInternalServerError.*\+.*err\.Error\(\)`)
)

func TestAgentHub500BodyDoesNotEmbedErrors(t *testing.T) {
	src, err := os.ReadFile("agenthub.go")
	if err != nil {
		t.Fatalf("read agenthub.go: %v", err)
	}
	for i, line := range strings.Split(string(src), "\n") {
		if leakPattern.MatchString(line) {
			t.Errorf("agenthub.go:%d embeds err.Error() in a 500 body: %s", i+1, strings.TrimSpace(line))
		}
		if direct500.MatchString(line) {
			t.Errorf("agenthub.go:%d writes a raw 500; use httputil.WriteInternalError: %s", i+1, strings.TrimSpace(line))
		}
	}
}
