// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package tcconfig

import (
	"testing"
	"time"
)

func TestMkfsEROFS(t *testing.T) {
	clearEnv(t, EnvMkfsEROFS)
	if got := MkfsEROFS(); got != "" {
		t.Fatalf("MkfsEROFS() unset = %q, want empty", got)
	}
	t.Setenv(EnvMkfsEROFS, "/opt/erofs-tools/mkfs.erofs")
	if got := MkfsEROFS(); got != "/opt/erofs-tools/mkfs.erofs" {
		t.Fatalf("MkfsEROFS() = %q, want the configured path", got)
	}
}

func TestEROFSLayerConcurrency(t *testing.T) {
	cases := []struct {
		name string
		val  string
		set  bool
		want int
	}{
		{name: "unset", want: 0},
		{name: "zero", val: "0", set: true, want: 0},
		{name: "negative", val: "-1", set: true, want: 0},
		{name: "non-numeric", val: "abc", set: true, want: 0},
		{name: "positive", val: "16", set: true, want: 16},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearEnv(t, EnvEROFSLayerConcurrency)
			if c.set {
				t.Setenv(EnvEROFSLayerConcurrency, c.val)
			}
			if got := EROFSLayerConcurrency(); got != c.want {
				t.Fatalf("EROFSLayerConcurrency() = %d, want %d", got, c.want)
			}
		})
	}
}

func TestEROFSBlobCacheDir(t *testing.T) {
	clearEnv(t, EnvEROFSBlobCacheDir)
	if got := EROFSBlobCacheDir(); got != "" {
		t.Fatalf("EROFSBlobCacheDir() unset = %q, want empty", got)
	}
	t.Setenv(EnvEROFSBlobCacheDir, "/var/cache/erofs")
	if got := EROFSBlobCacheDir(); got != "/var/cache/erofs" {
		t.Fatalf("EROFSBlobCacheDir() = %q, want the configured dir", got)
	}
}

func TestEROFSBlobCacheMaxDiskRatio(t *testing.T) {
	cases := []struct {
		name string
		val  string
		set  bool
		want float64
	}{
		{name: "unset", want: DefaultEROFSBlobCacheMaxDiskRatio},
		{name: "non-numeric", val: "nope", set: true, want: DefaultEROFSBlobCacheMaxDiskRatio},
		{name: "negative", val: "-0.1", set: true, want: DefaultEROFSBlobCacheMaxDiskRatio},
		{name: "above-one", val: "1.5", set: true, want: DefaultEROFSBlobCacheMaxDiskRatio},
		// 0 disables the cache per the doc comment; it is a valid, distinct value.
		{name: "zero-disables", val: "0", set: true, want: 0},
		{name: "valid-fraction", val: "0.5", set: true, want: 0.5},
		{name: "valid-one", val: "1", set: true, want: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearEnv(t, EnvEROFSBlobCacheMaxDiskRatio)
			if c.set {
				t.Setenv(EnvEROFSBlobCacheMaxDiskRatio, c.val)
			}
			if got := EROFSBlobCacheMaxDiskRatio(); got != c.want {
				t.Fatalf("EROFSBlobCacheMaxDiskRatio() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestEROFSBlobLease(t *testing.T) {
	cases := []struct {
		name string
		val  string
		set  bool
		want time.Duration
	}{
		{name: "unset", want: DefaultEROFSBlobLease},
		{name: "invalid", val: "not-a-duration", set: true, want: DefaultEROFSBlobLease},
		{name: "non-positive", val: "0s", set: true, want: DefaultEROFSBlobLease},
		{name: "valid", val: "2h", set: true, want: 2 * time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearEnv(t, EnvEROFSBlobLease)
			if c.set {
				t.Setenv(EnvEROFSBlobLease, c.val)
			}
			if got := EROFSBlobLease(); got != c.want {
				t.Fatalf("EROFSBlobLease() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestEROFSDeletingBlobPoll(t *testing.T) {
	cases := []struct {
		name string
		val  string
		set  bool
		want time.Duration
	}{
		{name: "unset", want: DefaultEROFSDeletingBlobPoll},
		{name: "invalid", val: "nope", set: true, want: DefaultEROFSDeletingBlobPoll},
		{name: "non-positive", val: "-5s", set: true, want: DefaultEROFSDeletingBlobPoll},
		{name: "valid", val: "30s", set: true, want: 30 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearEnv(t, EnvEROFSDeletingBlobPoll)
			if c.set {
				t.Setenv(EnvEROFSDeletingBlobPoll, c.val)
			}
			if got := EROFSDeletingBlobPoll(); got != c.want {
				t.Fatalf("EROFSDeletingBlobPoll() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestEROFSDeletingBlobWait(t *testing.T) {
	cases := []struct {
		name string
		val  string
		set  bool
		want time.Duration
	}{
		{name: "unset", want: DefaultEROFSDeletingBlobWait},
		{name: "invalid", val: "nope", set: true, want: DefaultEROFSDeletingBlobWait},
		{name: "non-positive", val: "0m", set: true, want: DefaultEROFSDeletingBlobWait},
		{name: "valid", val: "20m", set: true, want: 20 * time.Minute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearEnv(t, EnvEROFSDeletingBlobWait)
			if c.set {
				t.Setenv(EnvEROFSDeletingBlobWait, c.val)
			}
			if got := EROFSDeletingBlobWait(); got != c.want {
				t.Fatalf("EROFSDeletingBlobWait() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestArtifactDirectDownloadDisabled(t *testing.T) {
	cases := []struct {
		name string
		val  string
		set  bool
		want bool
	}{
		{name: "unset", want: false},
		{name: "invalid", val: "nope", set: true, want: false},
		{name: "false", val: "false", set: true, want: false},
		{name: "true", val: "true", set: true, want: true},
		{name: "one", val: "1", set: true, want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearEnv(t, EnvArtifactDirectDownloadDisabled)
			if c.set {
				t.Setenv(EnvArtifactDirectDownloadDisabled, c.val)
			}
			if got := ArtifactDirectDownloadDisabled(); got != c.want {
				t.Fatalf("ArtifactDirectDownloadDisabled() = %v, want %v", got, c.want)
			}
		})
	}
}
