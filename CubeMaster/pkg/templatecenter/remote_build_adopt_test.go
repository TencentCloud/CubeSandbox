// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"gorm.io/gorm"
)

func newRemoteBuildAdoptTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newMigrateSharedStoreTestDB(t)
	require.NoError(t, db.AutoMigrate(&models.TemplateImageJob{}, &models.TemplateReplica{}, &models.SnapshotRecord{}))
	return db
}

// Adoption must reuse the READY artifact while regenerating the create request
// from the adopting template's own job request.
func TestRegisterRemoteBuiltArtifactAdoptsReadyArtifactWithOwnResources(t *testing.T) {
	db := newRemoteBuildAdoptTestDB(t)

	const (
		fingerprint = "fp-shared-adopt"
		artifactID  = "rfs-shared-adopt"
	)
	// The artifact row carries the first builder's request (1C/1G).
	firstBuilderReq, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Containers:   []*sandboxtypes.Container{{Resources: &sandboxtypes.Resource{Cpu: "1000m", Mem: "1024Mi"}}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID:              artifactID,
		TemplateSpecFingerprint: fingerprint,
		Status:                  ArtifactStatusReady,
		Ext4SHA256:              "deadbeef",
		Ext4SizeBytes:           1024,
		DownloadToken:           "tok",
		MasterNodeIP:            "http://cube-master:8089",
		GeneratedRequestJSON:    string(firstBuilderReq),
		ImageConfigJSON:         `{"Entrypoint":["/bin/sh"]}`,
	}).Error)

	// The adopting template asks for 2C/2G.
	req := &sandboxtypes.CreateTemplateFromImageReq{
		Request:           &sandboxtypes.Request{RequestID: "req-adopt-test"},
		TemplateID:        "tpl-2c2g",
		InstanceType:      "cubebox",
		WritableLayerSize: "1Gi",
		ContainerOverrides: &sandboxtypes.ContainerOverrides{
			Resources: &sandboxtypes.Resource{Cpu: "2000m", Mem: "2048Mi"},
		},
	}
	record, generatedReq, adopted, err := registerRemoteBuiltArtifactOnSession(
		context.Background(), db, req,
		&RemoteBuildResult{ArtifactID: artifactID, TemplateSpecFingerprint: fingerprint},
		DockerImageConfig{},
	)
	require.NoError(t, err)
	require.True(t, adopted, "READY row with the same fingerprint must be adopted")
	require.NotNil(t, record)
	require.Equal(t, artifactID, record.ArtifactID, "adoption must keep the artifact id")
	require.NotNil(t, generatedReq)
	require.Equal(t, "cubebox", generatedReq.InstanceType)
	require.Equal(t, "cpu=2000m,mem=2048Mi", calculateRequestSpec(generatedReq),
		"adopted template must use its own resources")
}

// Adoption keeps the adopting template's settings and inherits the artifact's
// resolved UID/GID.
func TestRegisterRemoteBuiltArtifactAdoptsSharedArtifactWithOwnPerTemplateFields(t *testing.T) {
	db := newRemoteBuildAdoptTestDB(t)

	const (
		digest     = "docker.io/library/nginx@sha256:abc123"
		artifactID = "rfs-shared-per-template"
	)

	reqA := &sandboxtypes.CreateTemplateFromImageReq{
		Request:           &sandboxtypes.Request{RequestID: "req-a"},
		SourceImageRef:    "docker.io/library/nginx:latest",
		TemplateID:        "tpl-a",
		InstanceType:      "cubebox",
		NetworkType:       "tap",
		WritableLayerSize: "20Gi",
		ExposedPorts:      []int32{80},
		Lifecycle:         &cubeboxv1.TemplateLifecycleCommands{PostStart: []string{"/bin/a-start"}},
		ContainerOverrides: &sandboxtypes.ContainerOverrides{
			DnsConfig:   &sandboxtypes.DNSConfig{Servers: []string{"1.1.1.1"}},
			Annotations: map[string]string{"owner": "team-a"},
			SecurityContext: &sandboxtypes.ContainerSecurityContext{
				Privileged:    true,
				Capabilities:  &sandboxtypes.Capability{AddCapabilities: []string{"CAP_SYS_ADMIN"}},
				RunAsUsername: "sandbox",
			},
		},
	}
	reqB := &sandboxtypes.CreateTemplateFromImageReq{
		Request:           &sandboxtypes.Request{RequestID: "req-b"},
		SourceImageRef:    "docker.io/library/nginx:latest",
		TemplateID:        "tpl-b",
		InstanceType:      "microvm",
		NetworkType:       "vpc",
		WritableLayerSize: "30Gi",
		ExposedPorts:      []int32{8080, 18789, 49999},
		Lifecycle:         &cubeboxv1.TemplateLifecycleCommands{PostStart: []string{"/bin/b-start"}, PreStop: []string{"/bin/b-stop"}},
		ContainerOverrides: &sandboxtypes.ContainerOverrides{
			Resources:   &sandboxtypes.Resource{Cpu: "2000m", Mem: "4096Mi"},
			DnsConfig:   &sandboxtypes.DNSConfig{Servers: []string{"8.8.8.8"}},
			Annotations: map[string]string{"owner": "team-b"},
			SecurityContext: &sandboxtypes.ContainerSecurityContext{
				RunAsUsername: "sandbox",
				NoNewPrivs:    true,
			},
		},
	}

	fp := buildTemplateSpecFingerprint(reqA, digest)
	require.Equal(t, fp, buildTemplateSpecFingerprint(reqB, digest))

	artifact := &models.RootfsArtifact{
		ArtifactID:              artifactID,
		TemplateSpecFingerprint: fp,
		Status:                  ArtifactStatusReady,
		Ext4SHA256:              "deadbeef",
		Ext4SizeBytes:           2048,
		DownloadToken:           "tok-a",
		MasterNodeIP:            "http://cube-master:8089",
		WritableLayerSize:       reqA.WritableLayerSize,
		ImageConfigJSON:         `{"Entrypoint":["/bin/sh"]}`,
	}
	reqAResolved := withResolvedTemplateUser(reqA, &ResolvedTemplateUser{UID: 1000, GID: 1001, InPasswd: true})
	firstReq, err := generateTemplateCreateRequest(context.Background(), reqAResolved, artifact, DockerImageConfig{Entrypoint: []string{"/bin/sh"}}, artifact.MasterNodeIP)
	require.NoError(t, err)
	rawFirstReq, err := json.Marshal(firstReq)
	require.NoError(t, err)
	artifact.GeneratedRequestJSON = string(rawFirstReq)
	require.NoError(t, db.Create(artifact).Error)

	record, generatedReq, adopted, err := registerRemoteBuiltArtifactOnSession(
		context.Background(), db, reqB,
		&RemoteBuildResult{ArtifactID: "rfs-unused-b", TemplateSpecFingerprint: fp},
		DockerImageConfig{},
	)
	require.NoError(t, err)
	require.True(t, adopted)
	require.Equal(t, artifactID, record.ArtifactID)

	require.Equal(t, "tpl-b", generatedReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	require.Equal(t, "30Gi", generatedReq.Volumes[0].VolumeSource.EmptyDir.SizeLimit)
	require.Equal(t, "8080:18789:49999", generatedReq.Annotations[constants.AnnotationsExposedPort])
	require.Equal(t, "microvm", generatedReq.InstanceType)
	require.Equal(t, "vpc", generatedReq.NetworkType)

	c := generatedReq.Containers[0]
	require.Equal(t, "30Gi", c.Image.WritableLayerSize)
	require.Equal(t, "cpu=2000m,mem=4096Mi", calculateRequestSpec(generatedReq))
	require.Equal(t, []string{"8.8.8.8"}, c.DnsConfig.Servers)
	require.Equal(t, map[string]string{"owner": "team-b"}, c.Annotations)
	require.Equal(t, []string{"/bin/b-start"}, c.Lifecycle.GetPostStart())
	require.Equal(t, []string{"/bin/b-stop"}, c.Lifecycle.GetPreStop())

	require.Empty(t, c.SecurityContext.RunAsUsername)
	require.Equal(t, int64(1000), c.SecurityContext.RunAsUser.Value)
	require.Equal(t, int64(1001), c.SecurityContext.RunAsGroup.Value)
	require.True(t, c.SecurityContext.NoNewPrivs)
	require.Nil(t, c.SecurityContext.Capabilities,
		"runtime-only SecurityContext must come from the adopting template, not the artifact owner")
}
