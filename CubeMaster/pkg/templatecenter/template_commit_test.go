// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"gorm.io/gorm"
)

func newCommitFixtureRequests() (*types.CreateCubeSandboxReq, *types.CreateCubeSandboxReq) {
	createReq := &types.CreateCubeSandboxReq{
		Request:      &types.Request{RequestID: "req-1"},
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		NetworkType:  cubeboxv1.NetworkType_tap.String(),
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:      "tpl-commit-1",
			constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		},
	}
	storedReq := *createReq
	storedReq.Request = nil
	return createReq, &storedReq
}

func TestNewCommitTemplateImageJobRecordPersistsIdentityFields(t *testing.T) {
	createReq, storedReq := newCommitFixtureRequests()
	requestSnapshot, err := marshalTemplateCommitJobRequest(storedReq)
	if err != nil {
		t.Fatalf("marshalTemplateCommitJobRequest failed: %v", err)
	}
	record := newCommitTemplateImageJobRecord(
		"job-commit-1",
		"req-123",
		"tpl-commit-1",
		"node-a",
		"10.0.0.1",
		createReq,
		requestSnapshot,
		2,
		"job-prev",
	)
	if record.RequestID != "req-123" {
		t.Fatalf("RequestID=%q, want %q", record.RequestID, "req-123")
	}
	if record.Operation != JobOperationCommit {
		t.Fatalf("Operation=%q, want %q", record.Operation, JobOperationCommit)
	}
	if record.NodeID != "node-a" || record.NodeIP != "10.0.0.1" {
		t.Fatalf("Node identity not persisted: %#v", record)
	}
	if record.AttemptNo != 2 || record.RetryOfJobID != "job-prev" {
		t.Fatalf("Attempt metadata not persisted: %+v", record)
	}
	if record.TemplateSpecFingerprint == "" {
		t.Fatal("TemplateSpecFingerprint should be populated for commit jobs")
	}
	if record.TemplateSpecFingerprint != buildCommitTemplateSpecFingerprintFromSnapshot(requestSnapshot) {
		t.Fatalf("TemplateSpecFingerprint=%q, want fingerprint from request snapshot", record.TemplateSpecFingerprint)
	}
	if record.Status != JobStatusPending || record.Phase != JobPhaseSnapshotting {
		t.Fatalf("unexpected initial state: status=%q phase=%q", record.Status, record.Phase)
	}
}

func TestIsDuplicateKeyErrorClassifiesMySQLAndGormErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"gorm duplicated key sentinel", gorm.ErrDuplicatedKey, true},
		{"raw mysql 1062 text", errors.New("Error 1062 (23000): Duplicate entry '' for key 'idx_x'"), true},
		{"just contains 1062", errors.New("driver: 1062 conflict"), true},
		{"contains Duplicate entry", errors.New("Duplicate entry 'x' for key 'idx_y'"), true},
		{"postgres unique constraint", errors.New("ERROR: duplicate key value violates unique constraint \"uniq_cube_snapshot_id\" (SQLSTATE 23505)"), true},
		{"sqlite UNIQUE constraint", errors.New("UNIQUE constraint failed: t_cube_snapshot.snapshot_id"), true},
		{"unrelated error", errors.New("some other failure"), false},
	}
	for _, tc := range tests {
		if got := isDuplicateKeyError(tc.err); got != tc.want {
			t.Fatalf("%s: isDuplicateKeyError(%v)=%v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestBuildCommitFailureMessageNeverEmpty pins the regression that produced
// FAILED jobs with empty error_message: when cubelet returned a non-success Ret
// without filling RetMsg (or returned nil Ret entirely), the previous code path
// stored "" in t_cube_template_image_job, defeating post-mortem.
func TestBuildCommitFailureMessageNeverEmpty(t *testing.T) {
	tests := []struct {
		name      string
		rsp       *cubeboxv1.CommitSandboxResponse
		wantParts []string
	}{
		{
			name:      "nil response",
			rsp:       nil,
			wantParts: []string{"commit sandbox failed", "nil response"},
		},
		{
			name:      "nil Ret",
			rsp:       &cubeboxv1.CommitSandboxResponse{},
			wantParts: []string{"commit sandbox failed", "empty Ret"},
		},
		{
			name: "non-success code with empty retMsg",
			rsp: &cubeboxv1.CommitSandboxResponse{
				Ret: &errorcodev1.Ret{RetCode: 500, RetMsg: ""},
			},
			wantParts: []string{"commit sandbox failed", "retCode=500", "empty retMsg"},
		},
		{
			name: "non-success code with retMsg",
			rsp: &cubeboxv1.CommitSandboxResponse{
				Ret: &errorcodev1.Ret{RetCode: 500, RetMsg: "snapshot timed out"},
			},
			wantParts: []string{"commit sandbox failed", "retCode=500", "snapshot timed out"},
		},
		{
			name: "non-success code with whitespace-only retMsg is treated as empty",
			rsp: &cubeboxv1.CommitSandboxResponse{
				Ret: &errorcodev1.Ret{RetCode: 130599, RetMsg: "   \t\n"},
			},
			wantParts: []string{"commit sandbox failed", "retCode=130599", "empty retMsg"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildCommitFailureMessage(tc.rsp)
			if got == "" {
				t.Fatal("error_message must never be empty")
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(got, part) {
					t.Fatalf("missing %q in %q", part, got)
				}
			}
		})
	}
}

func TestSubmitTemplateCommitRejectsEmptyRequestID(t *testing.T) {
	// Pretend the store is initialised so we exercise the requestID guard
	// instead of the "store not initialised" early return.
	origDB := store.db
	store.db = &gorm.DB{}
	defer func() { store.db = origDB }()

	_, err := SubmitTemplateCommit(context.Background(), "   ", "sb-1", "node-a", "10.0.0.1", "tpl-out", nil)
	if err == nil || !strings.Contains(err.Error(), "requestID is required") {
		t.Fatalf("expected requestID guard error, got %v", err)
	}
}

func TestPrepareTemplateCommitRequestLoadsSandboxSpec(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()

	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*types.CreateCubeSandboxReq, error) {
		if sandboxID != "sb-1" {
			t.Fatalf("sandboxID=%q", sandboxID)
		}
		return &types.CreateCubeSandboxReq{
			Request: &types.Request{RequestID: "old-request"},
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "tpl-old",
			},
			InstanceType: "cubebox",
		}, nil
	}

	got, err := prepareTemplateCommitRequest(context.Background(), "req-new", "sb-1", "tpl-new", nil)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest: %v", err)
	}
	if got.RequestID != "req-new" {
		t.Fatalf("requestID=%q", got.RequestID)
	}
	if got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "tpl-new" {
		t.Fatalf("template annotation=%q", got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	}
}

func TestPrepareTemplateCommitRequestUsesExplicitOverride(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadCalls := 0
	loadSandboxCreateRequestFn = func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		loadCalls++
		return &types.CreateCubeSandboxReq{Annotations: map[string]string{}}, nil
	}

	override := &types.CreateCubeSandboxReq{
		InstanceType: "custom",
		Annotations:  map[string]string{},
	}
	got, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest: %v", err)
	}
	if got.InstanceType != "custom" || got.RequestID != "req-1" {
		t.Fatalf("unexpected request: %#v", got)
	}
	if got == override {
		t.Fatal("explicit override should be cloned before normalization")
	}
	if loadCalls != 1 {
		t.Fatalf("sandbox request resolver calls=%d, want 1", loadCalls)
	}
}

func TestPrepareTemplateCommitRequestInheritsTemplateManagedQos(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()

	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*types.CreateCubeSandboxReq, error) {
		if sandboxID != "sb-1" {
			t.Fatalf("sandboxID=%q", sandboxID)
		}
		return &types.CreateCubeSandboxReq{
			Annotations: map[string]string{
				constants.CubeAnnotationsNetWork: "network-qos",
				constants.CubeAnnotationsBlkQos:  "block-qos",
				constants.CubeAnnotationsFSQos:   "fs-qos",
			},
		}, nil
	}

	// This models the sanitized create_request returned by the public API:
	// template-managed network and block I/O annotations are absent, while the
	// legacy caller-managed filesystem annotation remains visible and mutable.
	override := &types.CreateCubeSandboxReq{
		InstanceType: "custom",
		Annotations: map[string]string{
			constants.CubeAnnotationsFSQos: "override-fs-qos",
		},
	}
	got, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest: %v", err)
	}
	if got.Annotations[constants.CubeAnnotationsNetWork] != "network-qos" ||
		got.Annotations[constants.CubeAnnotationsBlkQos] != "block-qos" ||
		got.Annotations[constants.CubeAnnotationsFSQos] != "override-fs-qos" {
		t.Fatalf("commit annotations=%v, want inherited template-managed qos and caller-managed filesystem qos", got.Annotations)
	}
	if got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "tpl-new" {
		t.Fatalf("template annotation=%q, want tpl-new", got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	}
}

func TestPrepareTemplateCommitRequestRejectsBlankInjectSecretOverride(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()

	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			CubeNetworkConfig: &types.CubeNetworkConfig{
				Rules: []*types.EgressRule{{
					Name: "openai",
					Action: &types.EgressRuleAction{
						Allow: true,
						Inject: []*types.EgressRuleInject{{
							Header: "Authorization",
							Secret: "sk-live-secret",
						}},
					},
				}},
			},
		}, nil
	}

	// Replaying a sanitized create_request with blank inject secret must fail fast
	// instead of silently committing a template with an empty upstream credential.
	override := &types.CreateCubeSandboxReq{
		CubeNetworkConfig: &types.CubeNetworkConfig{
			Rules: []*types.EgressRule{{
				Name: "openai",
				Action: &types.EgressRuleAction{
					Allow: true,
					Inject: []*types.EgressRuleInject{{
						Header: "Authorization",
						Secret: "",
					}},
				},
			}},
		},
	}
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override); !errors.Is(err, ErrInvalidCommitOverride) {
		t.Fatalf("blank inject secret error=%v, want ErrInvalidCommitOverride", err)
	}

	// Re-supplying the secret explicitly succeeds.
	override.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret = "sk-new-secret"
	got, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest with explicit secret: %v", err)
	}
	if got.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret != "sk-new-secret" {
		t.Fatalf("secret=%q, want sk-new-secret", got.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
	}

	// Deny rules (allow=false) never inject credentials, so a blank secret is ignored.
	override.CubeNetworkConfig.Rules[0].Action.Allow = false
	override.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret = ""
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override); err != nil {
		t.Fatalf("deny rule with blank inject secret should succeed: %v", err)
	}
}

func TestPrepareTemplateCommitRequestRestoresSanitizedArtifactCredentials(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()

	loadSandboxCreateRequestFn = func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			Containers: []*types.Container{{
				Name: "main",
				Image: &types.ImageSpec{
					Image: "rfs-1",
					Token: "registry-token",
					Annotations: map[string]string{
						constants.CubeAnnotationRootfsArtifactID:    "rfs-1",
						constants.CubeAnnotationRootfsArtifactURL:   "http://master/download?artifact_id=rfs-1&token=download-token",
						constants.CubeAnnotationRootfsArtifactToken: "download-token",
						constants.CubeAnnotationsImageToken:         "registry-token",
					},
				},
			}},
		}, nil
	}

	override := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID: "rfs-1",
				},
			},
		}},
	}
	got, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest: %v", err)
	}
	image := got.Containers[0].Image
	if image.Token != "registry-token" ||
		image.Annotations[constants.CubeAnnotationRootfsArtifactURL] == "" ||
		image.Annotations[constants.CubeAnnotationRootfsArtifactToken] != "download-token" ||
		image.Annotations[constants.CubeAnnotationsImageToken] != "registry-token" {
		t.Fatalf("restored image=%+v annotations=%v", image, image.Annotations)
	}

	override.Containers[0].Image.Image = "rfs-other"
	override.Containers[0].Image.Annotations = map[string]string{
		constants.CubeAnnotationRootfsArtifactID: "rfs-other",
	}
	override.Containers[0].Image.Token = ""
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override); !errors.Is(err, ErrInvalidCommitOverride) {
		t.Fatalf("mismatched artifact error=%v, want ErrInvalidCommitOverride", err)
	}

	// Caller-supplied artifact download URL/token must be rejected so a custom
	// URL can never be paired with the source sandbox's download token.
	customURLOverride := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID:  "rfs-1",
					constants.CubeAnnotationRootfsArtifactURL: "https://attacker.example/ext4?X-Amz-Signature=1",
				},
			},
		}},
	}
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", customURLOverride); !errors.Is(err, ErrInvalidCommitOverride) {
		t.Fatalf("custom artifact url error=%v, want ErrInvalidCommitOverride", err)
	}

	// Top-level artifact ID without a matching container download URL must also fail fast.
	topLevelOnlyOverride := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationRootfsArtifactID: "rfs-1",
		},
		Containers: []*types.Container{{
			Name:  "main",
			Image: &types.ImageSpec{Image: "rfs-1"},
		}},
	}
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", topLevelOnlyOverride); !errors.Is(err, ErrInvalidCommitOverride) {
		t.Fatalf("top-level artifact id without url error=%v, want ErrInvalidCommitOverride", err)
	}

	// Top-level artifact ID that disagrees with the restored container artifact ID
	// must fail fast so the template definition does not record the wrong base artifact.
	topLevelMismatchOverride := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationRootfsArtifactID: "rfs-other",
		},
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID: "rfs-1",
				},
			},
		}},
	}
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", topLevelMismatchOverride); !errors.Is(err, ErrInvalidCommitOverride) {
		t.Fatalf("mismatched top-level artifact id error=%v, want ErrInvalidCommitOverride", err)
	}

	// Matching top-level and container artifact IDs succeed with restored credentials.
	topLevelMatchOverride := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationRootfsArtifactID: "rfs-1",
		},
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID: "rfs-1",
				},
			},
		}},
	}
	if _, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", topLevelMatchOverride); err != nil {
		t.Fatalf("matching top-level artifact id: %v", err)
	}

	// Rotating image token via either field or annotation must not be overwritten
	// or polluted by the source sandbox's old token.
	tokenFieldOverride := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Token: "new-registry-token",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID: "rfs-1",
				},
			},
		}},
	}
	got, err = prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", tokenFieldOverride)
	if err != nil {
		t.Fatalf("token field rotation: %v", err)
	}
	if got.Containers[0].Image.Token != "new-registry-token" ||
		got.Containers[0].Image.Annotations[constants.CubeAnnotationsImageToken] != "" {
		t.Fatalf("token field rotation polluted annotation: %+v %v", got.Containers[0].Image, got.Containers[0].Image.Annotations)
	}

	tokenAnnOverride := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID: "rfs-1",
					constants.CubeAnnotationsImageToken:      "new-ann-token",
				},
			},
		}},
	}
	got, err = prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", tokenAnnOverride)
	if err != nil {
		t.Fatalf("token annotation rotation: %v", err)
	}
	if got.Containers[0].Image.Token != "" ||
		got.Containers[0].Image.Annotations[constants.CubeAnnotationsImageToken] != "new-ann-token" {
		t.Fatalf("token annotation rotation polluted field: %+v %v", got.Containers[0].Image, got.Containers[0].Image.Annotations)
	}
}

func TestPrepareTemplateCommitRequestInheritsVMHotplugLimitsOnOverride(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()

	loadSandboxCreateRequestFn = func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			Annotations: map[string]string{
				constants.CubeAnnotationVMMaxCPU:           "8",
				constants.CubeAnnotationVMMaxMemoryMB:      "4096",
				constants.CubeAnnotationVMSnapshotCPU:      "2",
				constants.CubeAnnotationVMSnapshotMemoryMB: "1024",
			},
		}, nil
	}

	override := &types.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Resources:    &types.Resource{Cpu: "4000m", Mem: "2048Mi"},
		Annotations: map[string]string{
			// Caller override omits VMMaxMemoryMB and tries to alter VMMaxCPU.
			constants.CubeAnnotationVMMaxCPU: "16",
		},
	}
	got, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-new", override)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest: %v", err)
	}
	if got.Annotations[constants.CubeAnnotationVMMaxCPU] != "8" ||
		got.Annotations[constants.CubeAnnotationVMMaxMemoryMB] != "4096" {
		t.Fatalf("expected VM hotplug ceilings inherited from base, got %v", got.Annotations)
	}
	if _, ok := got.Annotations[constants.CubeAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("expected snapshot_cpu scrubbed, got %v", got.Annotations)
	}
	if _, ok := got.Annotations[constants.CubeAnnotationVMSnapshotMemoryMB]; ok {
		t.Fatalf("expected snapshot_memory_mb scrubbed, got %v", got.Annotations)
	}
	if got.Resources != nil {
		t.Fatalf("expected top-level Resources cleared, got %+v", got.Resources)
	}
}

// TestPrepareTemplateCommitRequestScrubsInheritedAlias verifies the commit
// path strips the source template's alias annotation and label.
func TestPrepareTemplateCommitRequestScrubsInheritedAlias(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()

	loadSandboxCreateRequestFn = func(ctx context.Context, sandboxID string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			Request: &types.Request{RequestID: "old-request"},
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-old",
				constants.CubeAnnotationAppSnapshotTemplateAlias: "source-alias",
			},
			Labels: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateAlias: "source-alias",
			},
			InstanceType: "cubebox",
		}, nil
	}

	got, err := prepareTemplateCommitRequest(context.Background(), "req-new", "sb-1", "tpl-new", nil)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest: %v", err)
	}
	if _, ok := got.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias]; ok {
		t.Fatal("commit request must not carry the source alias annotation")
	}
	if _, ok := got.Labels[constants.CubeAnnotationAppSnapshotTemplateAlias]; ok {
		t.Fatal("commit request must not carry the source alias label")
	}
	if got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] != "tpl-new" {
		t.Fatalf("template annotation=%q", got.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	}
}

func TestPrepareTemplateCommitRequestPropagatesResolverError(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return nil, fmt.Errorf("base template lookup failed: %w", ErrTemplateNotFound)
	}

	for _, override := range []*types.CreateCubeSandboxReq{nil, {InstanceType: "custom"}} {
		_, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-legacy", "tpl-new", override)
		if !errors.Is(err, ErrTemplateNotFound) {
			t.Fatalf("override=%v: expected ErrTemplateNotFound, got %v", override != nil, err)
		}
	}
}

func TestPrepareTemplateCommitRequestRejectsMissingSandboxSpec(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	defer func() { loadSandboxCreateRequestFn = origLoad }()
	loadSandboxCreateRequestFn = func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return nil, nil
	}

	_, err := prepareTemplateCommitRequest(
		context.Background(),
		"req-1",
		"sb-missing",
		"tpl-new",
		&types.CreateCubeSandboxReq{InstanceType: "custom"},
	)
	if err == nil || !strings.Contains(err.Error(), "sandbox create request is empty") {
		t.Fatalf("expected missing sandbox spec error, got %v", err)
	}
}
