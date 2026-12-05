// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package virtiofs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
)

const deviceTagMaxLen = 36

// DeviceTag uses the same byte-length and hashing rules as the shim and agent.
// A name that fits is kept; a longer ID becomes v plus 32 SHA-256 hex characters.
func DeviceTag(id string) (string, error) {
	if len(id) <= deviceTagMaxLen {
		if !validDeviceTag(id) {
			return "", fmt.Errorf("invalid virtiofs tag %q", id)
		}
		return id, nil
	}
	sum := sha256.Sum256([]byte(id))
	return "v" + hex.EncodeToString(sum[:])[:32], nil
}

func validDeviceTag(tag string) bool {
	if tag == "" || tag == "." || tag == ".." || strings.ContainsRune(tag, 0) || strings.Contains(tag, "/") {
		return false
	}
	for _, r := range tag {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return len(tag) <= deviceTagMaxLen
}
