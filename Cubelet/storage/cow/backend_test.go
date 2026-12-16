// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cow

import (
	"strings"
	"testing"
)

func TestNormalizeBackend(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", BackendXFS, false},
		{"xfs", BackendXFS, false},
		{"XFS", BackendXFS, false},
		{"xfscow", BackendXFS, false},
		{"cubecow", BackendXFS, false},
		{"s3", "", true},
		{"S3", "", true},
		{"jfs", BackendJFS, false},
		{"JuiceFS", BackendJFS, false},
		{"cubestor", BackendCubestor, false},
		{"Cubestor", BackendCubestor, false},
		{"hybrid", "", true},
		{"cos", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeBackend(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("NormalizeBackend(%q) err=nil, want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("NormalizeBackend(%q) unexpected err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeBackend(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsReflinkBackend(t *testing.T) {
	t.Parallel()
	for _, b := range []string{"", "xfs", "jfs", "juicefs"} {
		if !IsReflinkBackend(b) {
			t.Fatalf("IsReflinkBackend(%q)=false, want true", b)
		}
	}
	for _, b := range []string{"s3", "cos"} {
		if IsReflinkBackend(b) {
			t.Fatalf("IsReflinkBackend(%q)=true, want false", b)
		}
	}
}

func TestNormalizeBackendRejectsRemovedS3(t *testing.T) {
	t.Parallel()
	_, err := NormalizeBackend("s3")
	if err == nil {
		t.Fatal(`NormalizeBackend("s3") err=nil, want removed-backend error`)
	}
	for _, want := range []string{"removed in v1.0.0", "cubestor", "jfs", "xfs"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}
