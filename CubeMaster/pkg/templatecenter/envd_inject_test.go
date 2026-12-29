// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func fakeEnvdBinary(s string) []byte {
	return append([]byte{0x7f, 'E', 'L', 'F'}, []byte(s)...)
}

func reqWithEnvdAnnotation(value string) *types.CreateTemplateFromImageReq {
	return &types.CreateTemplateFromImageReq{
		ContainerOverrides: &types.ContainerOverrides{
			Annotations: map[string]string{
				constants.CubeAnnotationsInjectEnvd: value,
			},
		},
	}
}

func TestNewEnvdInjectionPayloadFromBytesComputesSHA(t *testing.T) {
	data := fakeEnvdBinary("uploaded")
	payload, err := NewEnvdInjectionPayloadFromBytes(data)
	assert.NoError(t, err)
	assert.Equal(t, data, payload.Data)
	sum := sha256.Sum256(data)
	assert.Equal(t, hex.EncodeToString(sum[:]), payload.SHA256)
}

func TestNewEnvdInjectionPayloadFromBytesRejectsInvalidPayload(t *testing.T) {
	tests := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{name: "empty", data: nil, wantErr: "must not be empty"},
		{name: "not_elf", data: []byte("#!/bin/sh"), wantErr: "ELF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := NewEnvdInjectionPayloadFromBytes(tt.data)
			assert.Error(t, err)
			assert.Nil(t, payload)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestEnvdInjectionPayloadReleaseData(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("uploaded"))
	assert.NoError(t, err)
	assert.NotEmpty(t, payload.Data)

	payload.ReleaseData()

	assert.Nil(t, payload.Data)
	assert.NotEmpty(t, payload.SHA256)
}

func TestInjectEnvdPayloadIntoRootfsCopiesUploadedBinary(t *testing.T) {
	want := fakeEnvdBinary("ENVD-PAYLOAD-CONTENT")
	payload, err := NewEnvdInjectionPayloadFromBytes(want)
	assert.NoError(t, err)
	rootfs := t.TempDir()

	gotSHA, err := injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.NoError(t, err)
	assert.Equal(t, payload.SHA256, gotSHA)

	dst := filepath.Join(rootfs, constants.CubeEnvdInImagePath)
	got, err := os.ReadFile(dst)
	assert.NoError(t, err)
	assert.Equal(t, want, got)

	st, err := os.Stat(dst)
	assert.NoError(t, err)
	assert.Equal(t, os.FileMode(envdInjectionFileMode), st.Mode().Perm())

	replaced := fakeEnvdBinary("ENVD-PAYLOAD-REPLACED")
	payload2, err := NewEnvdInjectionPayloadFromBytes(replaced)
	assert.NoError(t, err)
	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload2)
	assert.NoError(t, err)
	got, err = os.ReadFile(dst)
	assert.NoError(t, err)
	assert.Equal(t, replaced, got)
}

func TestInjectEnvdPayloadIntoRootfsNilPayloadLeavesRootfsUntouched(t *testing.T) {
	rootfs := t.TempDir()
	sha, err := injectEnvdPayloadIntoRootfs(context.Background(), rootfs, nil)
	assert.NoError(t, err)
	assert.Empty(t, sha)
	_, err = os.Stat(filepath.Join(rootfs, constants.CubeEnvdInImagePath))
	assert.True(t, os.IsNotExist(err))
}

func TestInjectEnvdPayloadIntoRootfsRejectsLeafSymlink(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	outside := t.TempDir()
	hostTarget := filepath.Join(outside, "host-envd")
	assert.NoError(t, os.WriteFile(hostTarget, []byte("host"), 0o644))
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr/local/bin"), 0o755))
	assert.NoError(t, os.Symlink(hostTarget, filepath.Join(rootfs, constants.CubeEnvdInImagePath)))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.Error(t, err)
	assert.True(t, IsEnvdInjectImageError(err), "got %v", err)
	got, readErr := os.ReadFile(hostTarget)
	assert.NoError(t, readErr)
	assert.Equal(t, []byte("host"), got)
}

func TestInjectEnvdPayloadIntoRootfsParentAbsSymlinkDoesNotWriteHost(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	outside := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr/local"), 0o755))
	assert.NoError(t, os.Symlink(outside, filepath.Join(rootfs, "usr/local/bin")))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.NoError(t, err)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("envd inject wrote onto the host: %v", entries)
	}
	rebased := filepath.Join(rootfs, outside, "envd")
	got, readErr := os.ReadFile(rebased)
	assert.NoError(t, readErr)
	assert.Equal(t, payload.Data, got)
}

func TestInjectEnvdPayloadIntoRootfsRelativeParentDotDotDoesNotWriteHost(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	outside := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr/local"), 0o755))
	rel, err := filepath.Rel(filepath.Join(rootfs, "usr/local"), outside)
	assert.NoError(t, err)
	assert.NoError(t, os.Symlink(rel, filepath.Join(rootfs, "usr/local/bin")))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.NoError(t, err)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("envd inject wrote onto the host through relative parent: %v", entries)
	}
}

func TestInjectEnvdPayloadIntoRootfsIntermediateParentDoesNotWriteHost(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	outside := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr"), 0o755))
	assert.NoError(t, os.Symlink(outside, filepath.Join(rootfs, "usr/local")))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.NoError(t, err)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("envd inject wrote onto the host through intermediate parent: %v", entries)
	}
	rebased := filepath.Join(rootfs, outside, "bin/envd")
	got, readErr := os.ReadFile(rebased)
	assert.NoError(t, readErr)
	assert.Equal(t, payload.Data, got)
}

func TestInjectEnvdPayloadIntoRootfsRejectsDirectoryAtLeaf(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, constants.CubeEnvdInImagePath), 0o755))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.Error(t, err)
	assert.True(t, IsEnvdInjectImageError(err), "got %v", err)
}

func TestInjectEnvdPayloadIntoRootfsRejectsNonDirectoryParentComponent(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr"), 0o755))
	assert.NoError(t, os.WriteFile(filepath.Join(rootfs, "usr/local"), []byte("regular"), 0o644))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.Error(t, err)
	assert.True(t, IsEnvdInjectImageError(err), "got %v", err)
}

func TestInjectEnvdPayloadIntoRootfsParentSymlinkLoopRejected(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr/local"), 0o755))
	assert.NoError(t, os.Symlink("a", filepath.Join(rootfs, "usr/local/bin")))
	assert.NoError(t, os.Symlink("b", filepath.Join(rootfs, "usr/local/a")))
	assert.NoError(t, os.Symlink("a", filepath.Join(rootfs, "usr/local/b")))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.Error(t, err)
	assert.True(t, IsEnvdInjectImageError(err), "got %v", err)
}

func TestInjectEnvdPayloadIntoRootfsFollowsInRootRelativeParentSymlink(t *testing.T) {
	payload, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("ENV"))
	assert.NoError(t, err)
	rootfs := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(rootfs, "usr/local/libexec"), 0o755))
	assert.NoError(t, os.Symlink("libexec", filepath.Join(rootfs, "usr/local/bin")))

	_, err = injectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload)
	assert.NoError(t, err)
	got, readErr := os.ReadFile(filepath.Join(rootfs, "usr/local/libexec/envd"))
	assert.NoError(t, readErr)
	assert.Equal(t, payload.Data, got)
}

func TestBuildTemplateSpecFingerprintEnvdInfluence(t *testing.T) {
	envdReq := reqWithEnvdAnnotation("true")
	envdReq.SourceImageRef = "ubuntu:22.04"
	payloadV1, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("envd-v1"))
	assert.NoError(t, err)
	plainReq := &types.CreateTemplateFromImageReq{SourceImageRef: "ubuntu:22.04"}

	fpEnvdV1 := buildTemplateSpecFingerprintWithEnvdSHA(envdReq, "sha256:src", "", payloadV1.SHA256)
	fpPlain := buildTemplateSpecFingerprint(plainReq, "sha256:src")
	assert.NotEqual(t, fpEnvdV1, fpPlain)

	payloadV2, err := NewEnvdInjectionPayloadFromBytes(fakeEnvdBinary("envd-v2"))
	assert.NoError(t, err)
	fpEnvdV2 := buildTemplateSpecFingerprintWithEnvdSHA(envdReq, "sha256:src", "", payloadV2.SHA256)
	assert.NotEqual(t, fpEnvdV1, fpEnvdV2)

	disableReq := reqWithEnvdAnnotation("false")
	disableReq.SourceImageRef = "ubuntu:22.04"
	fpDisable := buildTemplateSpecFingerprint(disableReq, "sha256:src")
	fpDisableAgain := buildTemplateSpecFingerprint(disableReq, "sha256:src")
	assert.Equal(t, fpDisable, fpDisableAgain)
}
