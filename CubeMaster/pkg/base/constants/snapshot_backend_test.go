// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package constants

import (
	"strings"
	"testing"
)

func TestNormalizeSnapshotBackend(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: SnapshotBackendXFS},
		{in: "xfs", want: SnapshotBackendXFS},
		{in: "XFS", want: SnapshotBackendXFS},
		{in: "cubecow", want: SnapshotBackendXFS},
		{in: "s3", wantErr: true},
		{in: "S3", wantErr: true},
		{in: "jfs", want: SnapshotBackendJFS},
		{in: "JuiceFS", want: SnapshotBackendJFS},
		{in: "cubestor", want: SnapshotBackendCubestor},
		{in: "Cubestor", want: SnapshotBackendCubestor},
		{in: "hybrid", wantErr: true},
		{in: "nfs", wantErr: true},
	}
	for _, tc := range cases {
		got, err := NormalizeSnapshotBackend(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("NormalizeSnapshotBackend(%q) err=nil, want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("NormalizeSnapshotBackend(%q) err=%v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeSnapshotBackend(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveSnapshotBackend(t *testing.T) {
	t.Parallel()
	got, err := ResolveSnapshotBackend("", "  ", "jfs")
	if err != nil {
		t.Fatalf("ResolveSnapshotBackend err=%v", err)
	}
	if got != SnapshotBackendJFS {
		t.Fatalf("ResolveSnapshotBackend=%q, want jfs", got)
	}
	got, err = ResolveSnapshotBackend("", "")
	if err != nil {
		t.Fatalf("empty ResolveSnapshotBackend err=%v", err)
	}
	if got != SnapshotBackendXFS {
		t.Fatalf("empty ResolveSnapshotBackend=%q, want xfs", got)
	}
}

func TestOptionalSnapshotBackend(t *testing.T) {
	t.Parallel()
	got, ok, err := OptionalSnapshotBackend("", "")
	if err != nil || ok || got != "" {
		t.Fatalf("empty OptionalSnapshotBackend got=(%q,%v,%v)", got, ok, err)
	}
	got, ok, err = OptionalSnapshotBackend("", "jfs")
	if err != nil || !ok || got != SnapshotBackendJFS {
		t.Fatalf("OptionalSnapshotBackend jfs got=(%q,%v,%v)", got, ok, err)
	}
}

func TestSnapshotRemoteStatus(t *testing.T) {
	t.Parallel()
	if got := SnapshotRemoteStatus(SnapshotBackendJFS); got != RemoteStatusPending {
		t.Fatalf("jfs remote_status=%q, want %q", got, RemoteStatusPending)
	}
	if got := SnapshotRemoteStatus(SnapshotBackendXFS); got != "" {
		t.Fatalf("xfs remote_status=%q, want empty", got)
	}
	// Cubestor publishes its local overlay into the shared image in the
	// background, so the row must start pending for the poller to pick it up.
	if got := SnapshotRemoteStatus(SnapshotBackendCubestor); got != RemoteStatusPending {
		t.Fatalf("cubestor remote_status=%q, want %q", got, RemoteStatusPending)
	}
}

func TestIsRemoteTrackedBackend(t *testing.T) {
	t.Parallel()
	for _, b := range []string{"jfs", "juicefs", "cubestor"} {
		if !IsRemoteTrackedBackend(b) {
			t.Fatalf("%q must be remote tracked", b)
		}
	}
	for _, b := range []string{"", "xfs", "cubecow", "s3", "nfs"} {
		if IsRemoteTrackedBackend(b) {
			t.Fatalf("%q must not be remote tracked", b)
		}
	}
	if got := RemoteTrackedBackends(); len(got) != 2 || got[0] != SnapshotBackendJFS || got[1] != SnapshotBackendCubestor {
		t.Fatalf("RemoteTrackedBackends=%v", got)
	}
}

func TestNormalizeSnapshotBackendRejectsRemovedS3(t *testing.T) {
	t.Parallel()
	_, err := NormalizeSnapshotBackend("s3")
	if err == nil {
		t.Fatal(`NormalizeSnapshotBackend("s3") err=nil, want removed-backend error`)
	}
	for _, want := range []string{"removed in v1.0.0", "cubestor", "jfs", "xfs"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}
