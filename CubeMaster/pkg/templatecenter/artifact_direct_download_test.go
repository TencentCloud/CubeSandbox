// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func stubStoreBackend(t *testing.T, backend string) {
	t.Helper()
	old := currentArtifactStoreBackend
	currentArtifactStoreBackend = func() string { return backend }
	t.Cleanup(func() { currentArtifactStoreBackend = old })
}

func s3Artifact() *models.RootfsArtifact {
	return &models.RootfsArtifact{ArtifactID: "rfs-s3", StorageBackend: "s3", ObjectKey: "rfs-s3.ext4"}
}

func TestArtifactDirectDownloadURL(t *testing.T) {
	const signed = "https://minio.example/cube-volumes/rfs-s3.ext4?X-Amz-Signature=abc"
	signedOK := func(context.Context, *models.RootfsArtifact) (string, error) { return signed, nil }
	mustNotSign := func(t *testing.T) func(context.Context, *models.RootfsArtifact) (string, error) {
		return func(context.Context, *models.RootfsArtifact) (string, error) {
			t.Fatal("presign must not be called")
			return "", nil
		}
	}

	t.Run("s3 artifact gets a presigned url", func(t *testing.T) {
		stubStoreBackend(t, "s3")
		stubPresign(t, signedOK)
		if got := artifactDirectDownloadURL(context.Background(), s3Artifact()); got != signed {
			t.Fatalf("got %q, want %q", got, signed)
		}
	})
	t.Run("disabled by env", func(t *testing.T) {
		t.Setenv(envArtifactDirectDownloadDisabled, "true")
		stubStoreBackend(t, "s3")
		stubPresign(t, mustNotSign(t))
		if got := artifactDirectDownloadURL(context.Background(), s3Artifact()); got != "" {
			t.Fatalf("got %q, want empty when disabled", got)
		}
	})
	t.Run("fs backend stays on the master route", func(t *testing.T) {
		stubStoreBackend(t, "fs")
		stubPresign(t, mustNotSign(t))
		if got := artifactDirectDownloadURL(context.Background(), s3Artifact()); got != "" {
			t.Fatalf("got %q, want empty for fs backend", got)
		}
	})
	t.Run("local-disk artifact stays on the master route", func(t *testing.T) {
		stubStoreBackend(t, "s3")
		stubPresign(t, mustNotSign(t))
		if got := artifactDirectDownloadURL(context.Background(), &models.RootfsArtifact{ArtifactID: "rfs-local"}); got != "" {
			t.Fatalf("got %q, want empty for local-disk artifact", got)
		}
	})
	t.Run("artifact recorded on another backend stays on the master route", func(t *testing.T) {
		stubStoreBackend(t, "s3")
		stubPresign(t, mustNotSign(t))
		artifact := s3Artifact()
		artifact.StorageBackend = "fs"
		if got := artifactDirectDownloadURL(context.Background(), artifact); got != "" {
			t.Fatalf("got %q, want empty for an fs-recorded artifact", got)
		}
	})
	t.Run("artifact with only a stored s3 url gets a presigned url", func(t *testing.T) {
		stubStoreBackend(t, "s3")
		stubPresign(t, signedOK)
		artifact := &models.RootfsArtifact{ArtifactID: "rfs-old", ArtifactURL: "http://minio.example/cube-volumes/rfs-old.ext4?X-Amz-Signature=old"}
		if got := artifactDirectDownloadURL(context.Background(), artifact); got != signed {
			t.Fatalf("got %q, want %q for a row written before storage_backend existed", got, signed)
		}
	})
	t.Run("signing failure means no direct url", func(t *testing.T) {
		stubStoreBackend(t, "s3")
		stubPresign(t, func(context.Context, *models.RootfsArtifact) (string, error) { return "", errors.New("boom") })
		if got := artifactDirectDownloadURL(context.Background(), s3Artifact()); got != "" {
			t.Fatalf("got %q, want empty on signing error", got)
		}
	})
}

func TestArtifactDirectDownloadDisabledEnvValues(t *testing.T) {
	for value, disabled := range map[string]bool{
		"true": true, "1": true, "TRUE": true,
		"false": false, "0": false, "": false, "off": false,
	} {
		t.Setenv(envArtifactDirectDownloadDisabled, value)
		if got := artifactDirectDownloadDisabled(); got != disabled {
			t.Errorf("%s=%q: disabled=%t, want %t", envArtifactDirectDownloadDisabled, value, got, disabled)
		}
	}
}

// The generated create-sandbox request is persisted with the template
// definition, so it must not carry a presigned URL that expires after 7 days.
func TestGeneratedTemplateRequestHasNoDirectURL(t *testing.T) {
	stubStoreBackend(t, "s3")
	stubPresign(t, func(context.Context, *models.RootfsArtifact) (string, error) {
		return "https://minio.example/x?X-Amz-Signature=abc", nil
	})
	req := &types.CreateTemplateFromImageReq{
		Request:           &types.Request{RequestID: "req-1"},
		SourceImageRef:    "docker.io/library/nginx:latest",
		TemplateID:        "template-1",
		WritableLayerSize: "20Gi",
		InstanceType:      "cubebox",
		NetworkType:       "tap",
	}
	artifact := s3Artifact()
	artifact.DownloadToken = "tok"
	artifact.Ext4SHA256 = "sha"
	got, err := generateTemplateCreateRequest(context.Background(), req, artifact, DockerImageConfig{}, "http://master.example")
	if err != nil {
		t.Fatalf("generateTemplateCreateRequest() error = %v", err)
	}
	ann := got.Containers[0].Image.Annotations
	if _, ok := ann[constants.CubeAnnotationRootfsArtifactDirectURL]; ok {
		t.Fatalf("generated request must not persist a direct url, got %q", ann[constants.CubeAnnotationRootfsArtifactDirectURL])
	}
	if ann[constants.CubeAnnotationRootfsArtifactURL] == "" {
		t.Fatal("generated request must keep the CubeMaster download url")
	}
}

// Distribution keeps the legacy CubeMaster URL and token for every Cubelet and
// adds the direct URL alongside them.
func TestDistributeAddsDirectURLNextToLegacyAnnotations(t *testing.T) {
	const signed = "https://minio.example/cube-volumes/rfs-s3.ext4?X-Amz-Signature=abc"
	stubStoreBackend(t, "s3")
	stubPresign(t, func(context.Context, *models.RootfsArtifact) (string, error) { return signed, nil })

	var mu sync.Mutex
	var specs []*imagev1.ImageSpec
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(verifyArtifactServability, func(context.Context, *models.RootfsArtifact) error { return nil })
	patches.ApplyFunc(resolveTemplateNodes, func(string, []string) ([]*node.Node, error) {
		return []*node.Node{{InsID: "n1", IP: "10.0.0.1"}}, nil
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.CreateImage, func(_ context.Context, _ string, req *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		mu.Lock()
		specs = append(specs, req.Spec)
		mu.Unlock()
		return okCreateImage()
	})
	patches.ApplyFunc(UpsertReplica, func(context.Context, string, string, ReplicaStatus) error { return nil })
	patches.ApplyFunc(upsertArtifactNodePlacement, func(context.Context, string, string, string) error { return nil })

	artifact := readyDistributeArtifact("rfs-s3")
	artifact.StorageBackend = "s3"
	if _, _, ready, _, err := distributeRootfsArtifact(context.Background(),
		&types.CreateTemplateFromImageReq{InstanceType: "cubebox"},
		&types.CreateCubeSandboxReq{InstanceType: "cubebox"},
		artifact, "tpl-s3", "job-s3"); err != nil || ready != 1 {
		t.Fatalf("distributeRootfsArtifact() ready=%d err=%v, want 1/nil", ready, err)
	}
	if len(specs) != 1 {
		t.Fatalf("CreateImage calls = %d, want 1", len(specs))
	}
	ann := specs[0].Annotations
	if ann[constants.CubeAnnotationRootfsArtifactDirectURL] != signed {
		t.Fatalf("direct url annotation = %q, want %q", ann[constants.CubeAnnotationRootfsArtifactDirectURL], signed)
	}
	if ann[constants.CubeAnnotationRootfsArtifactURL] == "" || ann[constants.CubeAnnotationRootfsArtifactToken] != "tok" {
		t.Fatalf("legacy url/token annotations must stay: url=%q token=%q",
			ann[constants.CubeAnnotationRootfsArtifactURL], ann[constants.CubeAnnotationRootfsArtifactToken])
	}

	// With the switch off the same distribution sends only the legacy pair.
	t.Setenv(envArtifactDirectDownloadDisabled, "true")
	specs = nil
	if _, _, ready, _, err := distributeRootfsArtifact(context.Background(),
		&types.CreateTemplateFromImageReq{InstanceType: "cubebox"},
		&types.CreateCubeSandboxReq{InstanceType: "cubebox"},
		artifact, "tpl-s3", "job-s3"); err != nil || ready != 1 {
		t.Fatalf("distributeRootfsArtifact() with direct download disabled ready=%d err=%v, want 1/nil", ready, err)
	}
	if len(specs) != 1 {
		t.Fatalf("CreateImage calls = %d, want 1", len(specs))
	}
	if _, ok := specs[0].Annotations[constants.CubeAnnotationRootfsArtifactDirectURL]; ok {
		t.Fatal("direct url annotation must be absent when direct download is disabled")
	}
}
