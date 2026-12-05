// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

var write500WithErr = regexp.MustCompile(`WriteError\(c, http\.StatusInternalServerError, .*err\.Error\(\)`)

func TestAgentHub500BodyDoesNotEmbedErrors(t *testing.T) {
	src, err := os.ReadFile("agenthub.go")
	if err != nil {
		t.Fatalf("read agenthub.go: %v", err)
	}
	for i, line := range strings.Split(string(src), "\n") {
		if write500WithErr.MatchString(line) {
			t.Errorf("agenthub.go:%d embeds err.Error() in a 500 body: %s", i+1, strings.TrimSpace(line))
		}
	}
}
