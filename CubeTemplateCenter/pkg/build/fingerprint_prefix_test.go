// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import "testing"

func TestFingerprintPrefix(t *testing.T) {
	cases := []struct {
		name        string
		fingerprint string
		want        string
	}{
		{name: "empty", fingerprint: "", want: ""},
		{name: "short", fingerprint: "abc123", want: "abc123"},
		{name: "exactly 16", fingerprint: "0123456789abcdef", want: "0123456789abcdef"},
		{name: "long", fingerprint: "0123456789abcdef-extra-bytes", want: "0123456789abcdef"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fingerprintPrefix(tc.fingerprint); got != tc.want {
				t.Fatalf("fingerprintPrefix(%q) = %q, want %q", tc.fingerprint, got, tc.want)
			}
		})
	}
}
