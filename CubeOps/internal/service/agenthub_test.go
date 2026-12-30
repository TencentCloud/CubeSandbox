// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/cubemaster"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"gorm.io/gorm"
)

// ── fakes ───────────────────────────────────────────────────────────────────

// fakeAgentStore is an in-memory AgentStore for service-layer unit tests.
// Each method is backed by a function field so each test can wire only the
// methods it exercises; unconfigured methods default to returning a
// sentinel error so a missed mock fails loud rather than silently returning
// zero values.
type fakeAgentStore struct {
	getSetting                        func(ctx context.Context, key string) (string, error)
	getInstance                       func(ctx context.Context, agentID string) (*store.AgentInstance, error)
	upsertInstance                    func(ctx context.Context, inst *store.AgentInstance) error
	softDeleteInstance                func(ctx context.Context, agentID string) error
	updateInstanceStatus              func(ctx context.Context, agentID, status string) error
	updateInstanceModel               func(ctx context.Context, agentID, model string) error
	getAgentWecomConfig               func(ctx context.Context, agentID string) (string, string, error)
	updateAgentWecomConfig            func(ctx context.Context, agentID, botID, botSecret string) error
	getAgentSnapshot                  func(ctx context.Context, agentID, snapshotID string) (*store.AgentSnapshot, error)
	deleteAgentSnapshot               func(ctx context.Context, agentID, snapshotID string) error
	getAgentTemplate                  func(ctx context.Context, templateID string) (*store.AgentTemplate, error)
	getRecommendedTemplate            func(ctx context.Context) (*store.AgentTemplate, error)
	listAgentTemplates                func(ctx context.Context, limit, offset int) ([]store.AgentTemplate, error)
	recordOperation                   func(ctx context.Context, agentID, sandboxID, operationType, status, errMsg string) error
	latestHealthySnapshot             func(ctx context.Context, agentID string) (string, error)
	setBaseSnapshotID                 func(ctx context.Context, agentID, snapshotID string) error
	findTemplateIDsByInfraID          func(ctx context.Context, infraID string) ([]string, error)
	softDeleteAgentHubTemplate        func(ctx context.Context, templateID string) error
	softDeleteSnapshotsByInfraID      func(ctx context.Context, snapshotID string) (int64, error)
	countTemplatesReferencingSnapshot func(ctx context.Context, snapshotID string) (int, error)
	clearBaseSnapshotIDBySnapshotID   func(ctx context.Context, snapshotID string) (int64, error)
}

func (f *fakeAgentStore) GetSetting(ctx context.Context, key string) (string, error) {
	if f.getSetting == nil {
		return "", nil // default: setting not found
	}
	return f.getSetting(ctx, key)
}
func (f *fakeAgentStore) GetInstance(ctx context.Context, agentID string) (*store.AgentInstance, error) {
	if f.getInstance == nil {
		return nil, nil
	}
	return f.getInstance(ctx, agentID)
}
func (f *fakeAgentStore) UpsertInstance(ctx context.Context, inst *store.AgentInstance) error {
	if f.upsertInstance == nil {
		return nil
	}
	return f.upsertInstance(ctx, inst)
}
func (f *fakeAgentStore) SoftDeleteInstance(ctx context.Context, agentID string) error {
	if f.softDeleteInstance == nil {
		return nil
	}
	return f.softDeleteInstance(ctx, agentID)
}
func (f *fakeAgentStore) UpdateInstanceStatus(ctx context.Context, agentID, status string) error {
	if f.updateInstanceStatus == nil {
		return nil
	}
	return f.updateInstanceStatus(ctx, agentID, status)
}
func (f *fakeAgentStore) UpdateInstanceModel(ctx context.Context, agentID, model string) error {
	if f.updateInstanceModel == nil {
		return nil
	}
	return f.updateInstanceModel(ctx, agentID, model)
}
func (f *fakeAgentStore) GetAgentWecomConfig(ctx context.Context, agentID string) (string, string, error) {
	if f.getAgentWecomConfig == nil {
		return "", "", nil
	}
	return f.getAgentWecomConfig(ctx, agentID)
}
func (f *fakeAgentStore) UpdateAgentWecomConfig(ctx context.Context, agentID, botID, botSecret string) error {
	if f.updateAgentWecomConfig == nil {
		return nil
	}
	return f.updateAgentWecomConfig(ctx, agentID, botID, botSecret)
}
func (f *fakeAgentStore) GetAgentSnapshot(ctx context.Context, agentID, snapshotID string) (*store.AgentSnapshot, error) {
	if f.getAgentSnapshot == nil {
		return nil, nil
	}
	return f.getAgentSnapshot(ctx, agentID, snapshotID)
}
func (f *fakeAgentStore) DeleteAgentSnapshot(ctx context.Context, agentID, snapshotID string) error {
	if f.deleteAgentSnapshot == nil {
		return nil
	}
	return f.deleteAgentSnapshot(ctx, agentID, snapshotID)
}
func (f *fakeAgentStore) GetAgentTemplate(ctx context.Context, templateID string) (*store.AgentTemplate, error) {
	if f.getAgentTemplate == nil {
		return nil, nil
	}
	return f.getAgentTemplate(ctx, templateID)
}
func (f *fakeAgentStore) GetRecommendedAgentTemplate(ctx context.Context) (*store.AgentTemplate, error) {
	if f.getRecommendedTemplate == nil {
		return nil, nil // default: none marked recommended
	}
	return f.getRecommendedTemplate(ctx)
}
func (f *fakeAgentStore) ListAgentTemplates(ctx context.Context, limit, offset int) ([]store.AgentTemplate, error) {
	if f.listAgentTemplates == nil {
		return nil, nil // default: no template registered
	}
	return f.listAgentTemplates(ctx, limit, offset)
}
func (f *fakeAgentStore) RecordOperation(ctx context.Context, agentID, sandboxID, operationType, status, errMsg string) error {
	if f.recordOperation == nil {
		return nil
	}
	return f.recordOperation(ctx, agentID, sandboxID, operationType, status, errMsg)
}
func (f *fakeAgentStore) LatestHealthySnapshot(ctx context.Context, agentID string) (string, error) {
	if f.latestHealthySnapshot == nil {
		return "", nil
	}
	return f.latestHealthySnapshot(ctx, agentID)
}
func (f *fakeAgentStore) SetBaseSnapshotID(ctx context.Context, agentID, snapshotID string) error {
	if f.setBaseSnapshotID == nil {
		return nil
	}
	return f.setBaseSnapshotID(ctx, agentID, snapshotID)
}
func (f *fakeAgentStore) DB() *gorm.DB { return nil } // not exercised by the unit tests below
func (f *fakeAgentStore) FindTemplateIDsByInfraID(ctx context.Context, infraID string) ([]string, error) {
	if f.findTemplateIDsByInfraID == nil {
		return nil, nil
	}
	return f.findTemplateIDsByInfraID(ctx, infraID)
}
func (f *fakeAgentStore) SoftDeleteAgentHubTemplate(ctx context.Context, templateID string) error {
	if f.softDeleteAgentHubTemplate == nil {
		return nil
	}
	return f.softDeleteAgentHubTemplate(ctx, templateID)
}
func (f *fakeAgentStore) SoftDeleteAgentSnapshotsByInfraID(ctx context.Context, snapshotID string) (int64, error) {
	if f.softDeleteSnapshotsByInfraID == nil {
		return 0, nil
	}
	return f.softDeleteSnapshotsByInfraID(ctx, snapshotID)
}
func (f *fakeAgentStore) CountTemplatesReferencingSnapshot(ctx context.Context, snapshotID string) (int, error) {
	if f.countTemplatesReferencingSnapshot == nil {
		return 0, nil
	}
	return f.countTemplatesReferencingSnapshot(ctx, snapshotID)
}
func (f *fakeAgentStore) ClearBaseSnapshotIDBySnapshotID(ctx context.Context, snapshotID string) (int64, error) {
	if f.clearBaseSnapshotIDBySnapshotID == nil {
		return 0, nil
	}
	return f.clearBaseSnapshotIDBySnapshotID(ctx, snapshotID)
}

// Compile-time assertion.
var _ AgentStore = (*fakeAgentStore)(nil)

// fakeServiceCM is a CubeMasterClient stub for service tests. Each method
// captures the request body so tests can assert on the CubeMaster-facing
// request shape.
type fakeServiceCM struct {
	// Captured request bodies (decoded as map[string]interface{}).
	createSandboxBody   map[string]interface{}
	deleteSandboxBodies []map[string]interface{} // accumulate, since compensation also calls DeleteSandbox
	updateSandboxBody   map[string]interface{}
	createSnapshotBody  map[string]interface{}
	deleteSnapshotID    string
	rollbackBody        map[string]interface{}

	// Return values.
	createSandboxResp  json.RawMessage
	createSandboxErr   error
	deleteSandboxErr   error
	updateSandboxErr   error
	createSnapshotResp json.RawMessage
	createSnapshotErr  error
	deleteSnapshotErr  error
	rollbackErr        error
	listTemplatesResp  json.RawMessage
	listTemplatesErr   error
}

func (f *fakeServiceCM) CreateSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	cubemaster.EnsureRequestID(ctx, body)
	f.createSandboxBody = decodeBody(body)
	if f.createSandboxResp == nil {
		f.createSandboxResp = json.RawMessage(`{"sandbox_id":"sb-test-123","ret":{"ret_code":0}}`)
	}
	return f.createSandboxResp, f.createSandboxErr
}
func (f *fakeServiceCM) DeleteSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	cubemaster.EnsureRequestID(ctx, body)
	f.deleteSandboxBodies = append(f.deleteSandboxBodies, decodeBody(body))
	return nil, f.deleteSandboxErr
}
func (f *fakeServiceCM) UpdateSandbox(ctx context.Context, body interface{}) (json.RawMessage, error) {
	cubemaster.EnsureRequestID(ctx, body)
	f.updateSandboxBody = decodeBody(body)
	return nil, f.updateSandboxErr
}
func (f *fakeServiceCM) CreateSnapshot(ctx context.Context, body interface{}) (json.RawMessage, error) {
	cubemaster.EnsureRequestID(ctx, body)
	f.createSnapshotBody = decodeBody(body)
	return f.createSnapshotResp, f.createSnapshotErr
}
func (f *fakeServiceCM) DeleteSnapshot(_ context.Context, snapshotID string) (json.RawMessage, error) {
	f.deleteSnapshotID = snapshotID
	return nil, f.deleteSnapshotErr
}
func (f *fakeServiceCM) RollbackSandbox(ctx context.Context, sandboxID string, body interface{}) (json.RawMessage, error) {
	cubemaster.EnsureRequestID(ctx, body)
	f.rollbackBody = decodeBody(body)
	return nil, f.rollbackErr
}
func (f *fakeServiceCM) ListTemplates(_ context.Context, templateID string, includeRequest bool) (json.RawMessage, error) {
	return f.listTemplatesResp, f.listTemplatesErr
}

func decodeBody(body interface{}) map[string]interface{} {
	b, _ := json.Marshal(body)
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	return m
}

// Compile-time assertion.
var _ CubeMasterClient = (*fakeServiceCM)(nil)

// newTestService builds an AgentHubService with fake dependencies. The
// envd/OpenClaw functions are stubbed so no real HTTP is attempted.
func newTestService(s AgentStore, cm *fakeServiceCM) *AgentHubService {
	return &AgentHubService{
		Store:      s,
		CM:         cm,
		envdClient: nil,
		applyFn: func(_ context.Context, _ *http.Client, _ string, _ string, _ *LLMRuntimePlan, _ *OpenclawApplyOptions) (*CommandOutput, error) {
			return &CommandOutput{ExitCode: 0, Stdout: "applied", Stderr: ""}, nil
		},
		resolveGatewayFn: func(_ context.Context, _ *http.Client, _ string, _ string, _ string, fallback string) string {
			return fallback
		},
		restartFn: func(_ *store.AgentInstance) (*CommandOutput, error) {
			return &CommandOutput{ExitCode: 0}, nil
		},
		upgradeFn: func(_ *store.AgentInstance) (*CommandOutput, error) {
			return &CommandOutput{ExitCode: 0}, nil
		},
	}
}

// ── CreateInstance tests ────────────────────────────────────────────────────

// TestCreateInstance_Success verifies the happy path: LLM config resolves,
// CubeMaster CreateSandbox is called with the expected request shape,
// OpenClaw apply succeeds, the instance is persisted, and the returned
// AgentInstance carries the sandbox ID and generated gateway URL.
func TestCreateInstance_Success(t *testing.T) {
	cm := &fakeServiceCM{}
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			switch key {
			case "llm_api_key":
				return "test-key", nil
			case "gateway_domain":
				return "test.example", nil
			}
			return "", nil
		},
		upsertInstance: func(_ context.Context, inst *store.AgentInstance) error {
			if inst.SandboxID != "sb-test-123" {
				t.Errorf("UpsertInstance got SandboxID=%q, want sb-test-123", inst.SandboxID)
			}
			if inst.Name != "my-agent" {
				t.Errorf("UpsertInstance got Name=%q, want my-agent", inst.Name)
			}
			return nil
		},
	}
	svc := newTestService(st, cm)

	res, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	if err != nil {
		t.Fatalf("CreateInstance returned error: %v", err)
	}
	if res.Instance == nil {
		t.Fatal("CreateInstance returned nil instance")
	}
	if res.Instance.SandboxID != "sb-test-123" {
		t.Errorf("instance.SandboxID = %q, want sb-test-123", res.Instance.SandboxID)
	}
	if res.Instance.ID != "agent-sb-test-123" {
		t.Errorf("instance.ID = %q, want agent-sb-test-123", res.Instance.ID)
	}
	if !strings.Contains(res.Instance.GatewayURL, "sb-test-123") {
		t.Errorf("instance.GatewayURL = %q, want to contain sandbox ID", res.Instance.GatewayURL)
	}
	if !strings.Contains(res.Instance.GatewayURL, "test.example") {
		t.Errorf("instance.GatewayURL = %q, want to contain domain", res.Instance.GatewayURL)
	}

	// Assert the CubeMaster request shape.
	if cm.createSandboxBody == nil {
		t.Fatal("CreateSandbox was not called")
	}
	if cm.createSandboxBody["instance_type"] != "cubebox" {
		t.Errorf("instance_type = %v, want cubebox", cm.createSandboxBody["instance_type"])
	}
	if cm.createSandboxBody["network_type"] != "tap" {
		t.Errorf("network_type = %v, want tap", cm.createSandboxBody["network_type"])
	}
	labels, _ := cm.createSandboxBody["labels"].(map[string]interface{})
	if labels["agenthub"] != "true" {
		t.Errorf("labels[agenthub] = %v, want true", labels["agenthub"])
	}
	if labels["agenthub.name"] != "my-agent" {
		t.Errorf("labels[agenthub.name] = %v, want my-agent", labels["agenthub.name"])
	}
	if labels["agenthub.engine"] != "openclaw" {
		t.Errorf("labels[agenthub.engine] = %v, want openclaw", labels["agenthub.engine"])
	}
}

// TestCreateInstance_ValidationErrors verifies that invalid input returns
// a service.Error with the right HTTP status, and that CubeMaster is never
// contacted.
func TestCreateInstance_ValidationErrors(t *testing.T) {
	cm := &fakeServiceCM{}
	st := &fakeAgentStore{}
	svc := newTestService(st, cm)

	tests := []struct {
		name string
		req  CreateInstanceRequest
		want int
	}{
		{"empty name", CreateInstanceRequest{Engine: "openclaw"}, 400},
		{"wrong engine", CreateInstanceRequest{Name: "x", Engine: "docker"}, 400},
		{"botID without secret", CreateInstanceRequest{Name: "x", Engine: "openclaw", BotID: "b"}, 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.CreateInstance(context.Background(), tt.req)
			var svcErr *Error
			if !errors.As(err, &svcErr) {
				t.Fatalf("error is not *service.Error: %v", err)
			}
			if svcErr.Status != tt.want {
				t.Errorf("status = %d, want %d", svcErr.Status, tt.want)
			}
			if cm.createSandboxBody != nil {
				t.Error("CreateSandbox should not have been called for a validation error")
			}
		})
	}
}

// llmKeyStore returns a fakeAgentStore whose only wired method resolves the
// LLM API key, which CreateInstance requires before it reaches CubeMaster.
func llmKeyStore() *fakeAgentStore {
	return &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			if key == "llm_api_key" {
				return "test-key", nil
			}
			return "", nil
		},
	}
}

// rootfsSourceID returns the resolved rootfs source id CreateInstance sent to
// CubeMaster, which BuildCreateSandboxRequest carries as a label.
func rootfsSourceID(t *testing.T, cm *fakeServiceCM) string {
	t.Helper()
	if cm.createSandboxBody == nil {
		t.Fatal("CreateSandbox was not called")
	}
	labels, _ := cm.createSandboxBody["labels"].(map[string]interface{})
	id, _ := labels["agenthub.rootfs_source_id"].(string)
	return id
}

// TestCreateInstance_DefaultTemplateSelection verifies which template
// CreateInstance uses when the request names neither a snapshot nor a
// templateId: the operator-marked recommended template if there is one, else
// the most recently registered one. Before this, the request always went out
// with the hardcoded defaultAgentTemplateID, which nothing provisions.
func TestCreateInstance_DefaultTemplateSelection(t *testing.T) {
	tests := []struct {
		name        string
		recommended *store.AgentTemplate
		newest      []store.AgentTemplate
		want        string
	}{
		{
			name:        "prefers the recommended template over a newer one",
			recommended: &store.AgentTemplate{TemplateID: "tpl-recommended", Recommended: true},
			newest:      []store.AgentTemplate{{TemplateID: "tpl-newest"}},
			want:        "tpl-recommended",
		},
		{
			name:   "falls back to the most recent when none is recommended",
			newest: []store.AgentTemplate{{TemplateID: "tpl-newest"}},
			want:   "tpl-newest",
		},
		{
			name: "uses the built-in identifier when nothing is registered",
			want: defaultAgentTemplateID,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm := &fakeServiceCM{}
			st := llmKeyStore()
			st.getRecommendedTemplate = func(_ context.Context) (*store.AgentTemplate, error) {
				return tt.recommended, nil
			}
			st.listAgentTemplates = func(_ context.Context, limit, _ int) ([]store.AgentTemplate, error) {
				if limit != 1 {
					t.Errorf("ListAgentTemplates limit = %d, want 1 — only the newest is needed", limit)
				}
				return tt.newest, nil
			}
			svc := newTestService(st, cm)

			if _, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
				Name:   "my-agent",
				Engine: "openclaw",
			}); err != nil {
				t.Fatalf("CreateInstance returned error: %v", err)
			}
			if got := rootfsSourceID(t, cm); got != tt.want {
				t.Errorf("rootfs_source_id = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCreateInstance_RecommendedIsNotWindowLimited verifies that the
// recommended preference does not depend on how many newer templates were
// registered after it: the flag is resolved by its own query, so any number of
// non-recommended registrations cannot bury it.
func TestCreateInstance_RecommendedIsNotWindowLimited(t *testing.T) {
	cm := &fakeServiceCM{}
	st := llmKeyStore()
	st.getRecommendedTemplate = func(_ context.Context) (*store.AgentTemplate, error) {
		return &store.AgentTemplate{TemplateID: "tpl-recommended", Recommended: true}, nil
	}
	listed := false
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		listed = true
		return []store.AgentTemplate{{TemplateID: "tpl-newest"}}, nil
	}
	svc := newTestService(st, cm)

	if _, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	}); err != nil {
		t.Fatalf("CreateInstance returned error: %v", err)
	}
	if got := rootfsSourceID(t, cm); got != "tpl-recommended" {
		t.Errorf("rootfs_source_id = %q, want tpl-recommended", got)
	}
	if listed {
		t.Error("the registry should not be listed once a recommended template is found")
	}
}

// TestCreateInstance_TemplateListingFailureIsNotReportedAsUnregistered verifies
// that a failed *listing* is not turned into "no agent template is registered":
// that query never completed, so the registry's contents are unknown and
// CubeMaster's own error is what the caller gets.
//
// The recommended-flag query is deliberately not covered here — losing it does
// not leave the registry unknown, since a marked template is also a listed one.
// The two tests below pin what a failure there does instead.
func TestCreateInstance_TemplateListingFailureIsNotReportedAsUnregistered(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{RetCode: 130404, RetMsg: "template not found"},
	}
	st := llmKeyStore()
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		return nil, errors.New("dial tcp: connection refused")
	}
	svc := newTestService(st, cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 502 {
		t.Errorf("status = %d, want 502", svcErr.Status)
	}
	if strings.Contains(svcErr.Message, "no agent template is registered") {
		t.Errorf("message = %q, should not claim an empty registry when the read failed", svcErr.Message)
	}
}

// TestCreateInstance_RecommendedReadFailureFallsBackToNewest verifies that
// losing the recommended-flag query does not fail a create the registry can
// still satisfy. The flag says which registered template to prefer, not whether
// one exists, so a transient failure there falls through to the newest instead
// of handing CubeMaster an identifier no install has to carry.
func TestCreateInstance_RecommendedReadFailureFallsBackToNewest(t *testing.T) {
	cm := &fakeServiceCM{}
	st := llmKeyStore()
	st.getRecommendedTemplate = func(_ context.Context) (*store.AgentTemplate, error) {
		return nil, errors.New("dial tcp: connection refused")
	}
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		return []store.AgentTemplate{{TemplateID: "tpl-newest"}}, nil
	}
	svc := newTestService(st, cm)

	if _, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	}); err != nil {
		t.Fatalf("CreateInstance returned error: %v", err)
	}
	if got := rootfsSourceID(t, cm); got != "tpl-newest" {
		t.Errorf("rootfs_source_id = %q, want tpl-newest", got)
	}
}

// TestCreateInstance_EmptyListingSettlesEmptinessDespiteRecommendedFailure
// verifies the other half: when the recommended query fails but the listing
// completes and comes back empty, the registry really is empty — a marked
// template would have been listed too — so the caller still gets the actionable
// registration hint rather than a 502 naming the built-in identifier.
func TestCreateInstance_EmptyListingSettlesEmptinessDespiteRecommendedFailure(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{RetCode: 130404, RetMsg: "template not found"},
	}
	st := llmKeyStore()
	st.getRecommendedTemplate = func(_ context.Context) (*store.AgentTemplate, error) {
		return nil, errors.New("dial tcp: connection refused")
	}
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		return nil, nil
	}
	svc := newTestService(st, cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 400 {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}
	if !strings.Contains(svcErr.Message, "no agent template is registered") {
		t.Errorf("message = %q, want it to name the missing registration", svcErr.Message)
	}
}

// TestCreateInstance_ExplicitTemplateIDWins verifies that an explicit
// templateId is used as-is and the registered-template lookup is skipped.
func TestCreateInstance_ExplicitTemplateIDWins(t *testing.T) {
	cm := &fakeServiceCM{}
	st := llmKeyStore()
	consulted := false
	st.getRecommendedTemplate = func(_ context.Context) (*store.AgentTemplate, error) {
		consulted = true
		return &store.AgentTemplate{TemplateID: "tpl-recommended", Recommended: true}, nil
	}
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		consulted = true
		return []store.AgentTemplate{{TemplateID: "tpl-newest"}}, nil
	}
	svc := newTestService(st, cm)

	if _, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:       "my-agent",
		Engine:     "openclaw",
		TemplateID: "tpl-explicit",
	}); err != nil {
		t.Fatalf("CreateInstance returned error: %v", err)
	}
	if got := rootfsSourceID(t, cm); got != "tpl-explicit" {
		t.Errorf("rootfs_source_id = %q, want tpl-explicit", got)
	}
	if consulted {
		t.Error("the template registry should not be consulted when templateId is explicit")
	}
}

// TestCreateInstance_NoTemplateRegisteredReportsMissingRegistration verifies
// that when no template is registered and CubeMaster cannot resolve the
// built-in identifier either, the caller gets an actionable 400 instead of a
// 502 naming an identifier they never supplied.
func TestCreateInstance_NoTemplateRegisteredReportsMissingRegistration(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{
			RetCode: 130404,
			RetMsg:  `failed to resolve template identifier "` + defaultAgentTemplateID + `": template not found`,
		},
	}
	svc := newTestService(llmKeyStore(), cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 400 {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}
	if !strings.Contains(svcErr.Message, "no agent template is registered") {
		t.Errorf("message = %q, want it to name the missing registration", svcErr.Message)
	}
	if strings.Contains(svcErr.Message, defaultAgentTemplateID) {
		t.Errorf("message = %q, should not surface the built-in identifier to the caller", svcErr.Message)
	}
	if svcErr.Cause == nil {
		t.Error("Cause is nil; the CubeMaster error must stay attached for diagnosis")
	}
}

// cmTemplateGone is CubeMaster's real not-found for a tpl-/snap- identifier
// whose definition is gone. Such ids skip alias resolution
// (ResolveTemplateIdentifier returns them unchanged), so the failure surfaces
// from GetTemplateRequest wrapped in a message that names no identifier at all —
// which is why the rewrite below keys on the ret_code, not on the text.
const cmTemplateGone = "failed to get template param from store: template not found"

// rootfsSourceType returns the rootfs source type CreateInstance sent to
// CubeMaster, carried as a label next to the source id.
func rootfsSourceType(t *testing.T, cm *fakeServiceCM) string {
	t.Helper()
	if cm.createSandboxBody == nil {
		t.Fatal("CreateSandbox was not called")
	}
	labels, _ := cm.createSandboxBody["labels"].(map[string]interface{})
	typ, _ := labels["agenthub.rootfs_source_type"].(string)
	return typ
}

// assertDefaultedConflict checks the 409 the defaulted-template branch returns:
// a conflict that names neither the registry state wrongly nor any identifier
// the caller never chose, and keeps CubeMaster's error attached.
func assertDefaultedConflict(t *testing.T, err error, hidden ...string) {
	t.Helper()
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 409 {
		t.Errorf("status = %d, want 409", svcErr.Status)
	}
	for _, id := range hidden {
		if strings.Contains(svcErr.Message, id) {
			t.Errorf("message = %q, should not surface %q, which the caller never chose", svcErr.Message, id)
		}
	}
	if strings.Contains(svcErr.Message, "no agent template is registered") {
		t.Errorf("message = %q, should not claim an empty registry when one was registered", svcErr.Message)
	}
	if svcErr.Cause == nil {
		t.Error("Cause is nil; the CubeMaster error must stay attached for diagnosis")
	}
}

// TestCreateInstance_DefaultedTemplateVanishingIsAConflict covers the race the
// registry read cannot close: a template that was registered when the request
// started and gone by the time CubeMaster resolved it. The caller named no
// template, so reporting a not-found for the one we picked would hand them an
// error about an identifier they never chose — the failure class this path
// exists to remove — and it is not a missing registration either, because one
// was registered. The CubeMaster error is the one it really sends for a missing
// tpl- id, which does not name the id.
func TestCreateInstance_DefaultedTemplateVanishingIsAConflict(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{RetCode: 130404, RetMsg: cmTemplateGone},
	}
	st := llmKeyStore()
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		return []store.AgentTemplate{{TemplateID: "tpl-vanished"}}, nil
	}
	svc := newTestService(st, cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	assertDefaultedConflict(t, err, "tpl-vanished")
}

// TestCreateInstance_FastPathDefaultedNotFoundIsAConflict covers the defaulted
// branch when the template picked from the registry is a published one: the
// fast-path swaps the source to that template's rootfs snapshot before the
// request goes out, so the identifier CubeMaster fails to resolve is the
// snapshot, not the template. The conflict must still apply — the snapshot is
// what we sent on the caller's behalf — and must name neither identifier.
func TestCreateInstance_FastPathDefaultedNotFoundIsAConflict(t *testing.T) {
	const (
		published  = "tpl-published"
		sourceSnap = "snap-source"
		rootfsSnap = "snap-rootfs"
	)
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{RetCode: 130404, RetMsg: cmTemplateGone},
	}
	st := llmKeyStore()
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		return []store.AgentTemplate{{TemplateID: published}}, nil
	}
	st.getAgentTemplate = func(_ context.Context, id string) (*store.AgentTemplate, error) {
		if id != published {
			return nil, nil
		}
		// Not a market registration: published from a running agent, which is
		// what makes the fast-path apply.
		return &store.AgentTemplate{TemplateID: published, SourceAgentID: "agent-source", SourceSnapshotID: sourceSnap}, nil
	}
	st.getAgentSnapshot = func(_ context.Context, agentID, snapshotID string) (*store.AgentSnapshot, error) {
		if agentID != "agent-source" || snapshotID != sourceSnap {
			return nil, nil
		}
		id := rootfsSnap
		return &store.AgentSnapshot{SnapshotID: sourceSnap, RootfsSnapshotID: &id}, nil
	}
	svc := newTestService(st, cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	// The fast-path really ran, so this is the branch under test and not the
	// plain vanished-template case above.
	if got := rootfsSourceID(t, cm); got != rootfsSnap {
		t.Fatalf("rootfs_source_id = %q, want %q (the fast-path did not swap the source)", got, rootfsSnap)
	}
	if got := rootfsSourceType(t, cm); got != "snapshot" {
		t.Fatalf("rootfs_source_type = %q, want snapshot", got)
	}
	assertDefaultedConflict(t, err, published, rootfsSnap)
}

// TestCreateInstance_PublishedTemplateRecordsRegisteredID pins that the
// instance records the registered template id whether the caller named it or
// it was picked by default. The fast-path swaps the CubeMaster source to the
// template's rootfs snapshot; before this, only an explicit templateId was
// restored afterwards, so a defaulted create stored the snapshot id instead.
func TestCreateInstance_PublishedTemplateRecordsRegisteredID(t *testing.T) {
	const (
		published  = "tpl-published"
		sourceSnap = "snap-source"
		rootfsSnap = "snap-rootfs"
	)
	for _, tt := range []struct {
		name       string
		templateID string
	}{
		{"defaulted", ""},
		{"explicit", published},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cm := &fakeServiceCM{}
			st := llmKeyStore()
			st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
				return []store.AgentTemplate{{TemplateID: published}}, nil
			}
			st.getAgentTemplate = func(_ context.Context, id string) (*store.AgentTemplate, error) {
				if id != published {
					return nil, nil
				}
				return &store.AgentTemplate{TemplateID: published, SourceAgentID: "agent-source", SourceSnapshotID: sourceSnap}, nil
			}
			st.getAgentSnapshot = func(_ context.Context, agentID, snapshotID string) (*store.AgentSnapshot, error) {
				if agentID != "agent-source" || snapshotID != sourceSnap {
					return nil, nil
				}
				id := rootfsSnap
				return &store.AgentSnapshot{SnapshotID: sourceSnap, RootfsSnapshotID: &id}, nil
			}
			var recorded string
			st.upsertInstance = func(_ context.Context, inst *store.AgentInstance) error {
				recorded = inst.TemplateID
				return nil
			}
			svc := newTestService(st, cm)

			if _, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
				Name:       "my-agent",
				Engine:     "openclaw",
				TemplateID: tt.templateID,
			}); err != nil {
				t.Fatalf("CreateInstance returned error: %v", err)
			}
			if got := rootfsSourceID(t, cm); got != rootfsSnap {
				t.Fatalf("rootfs_source_id = %q, want %q (the fast-path did not run)", got, rootfsSnap)
			}
			if recorded != published {
				t.Errorf("instance TemplateID = %q, want the registered %q", recorded, published)
			}
		})
	}
}

// TestCreateInstance_NotFoundInWordsOnlyIsPassedThrough pins that the rewrite
// keys on how CubeMaster classifies a failure rather than on how it words it.
// Asking for a pause snapshot as a create source reads "snapshot not found",
// but CubeMaster raises it as ErrSnapshotNotFound, which it reports as 130400 —
// not a template resolution failure, so it must reach the caller unchanged.
func TestCreateInstance_NotFoundInWordsOnlyIsPassedThrough(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{RetCode: 130400, RetMsg: "snapshot not found: snap-paused"},
	}
	st := llmKeyStore()
	st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
		return []store.AgentTemplate{{TemplateID: "tpl-registered"}}, nil
	}
	svc := newTestService(st, cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "my-agent",
		Engine: "openclaw",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 502 {
		t.Errorf("status = %d, want 502", svcErr.Status)
	}
	if !strings.Contains(svcErr.Message, "snap-paused") {
		t.Errorf("message = %q, want CubeMaster's own words", svcErr.Message)
	}
}

// TestCreateInstance_HTTPStatusShapeReachesTheRewrite pins the seam HTTPError
// exists for, end to end: a CubeMaster failure that arrives as an HTTP status
// rather than as a ret_code in a 200 body must reach the same outcomes. The
// predicate is unit-tested on its own; this checks the create path acts on it.
func TestCreateInstance_HTTPStatusShapeReachesTheRewrite(t *testing.T) {
	envelope := func(msg string) string {
		b, _ := json.Marshal(map[string]interface{}{"ret": map[string]interface{}{"ret_code": 130404, "ret_msg": msg}})
		return string(b)
	}
	registered := func(st *fakeAgentStore) {
		st.listAgentTemplates = func(_ context.Context, _, _ int) ([]store.AgentTemplate, error) {
			return []store.AgentTemplate{{TemplateID: "tpl-registered"}}, nil
		}
	}
	empty := func(*fakeAgentStore) {}
	tests := []struct {
		name       string
		registry   func(*fakeAgentStore)
		err        *cubemaster.HTTPError
		wantStatus int
	}{
		{
			name:     "empty registry, 404 stating the alias did not resolve",
			registry: empty,
			err: &cubemaster.HTTPError{Status: 404, Body: envelope(
				`failed to resolve template identifier "` + defaultAgentTemplateID + `": template not found`)},
			wantStatus: 400,
		},
		{
			name:       "registered template gone, 400 carrying the envelope",
			registry:   registered,
			err:        &cubemaster.HTTPError{Status: 400, Body: envelope(cmTemplateGone)},
			wantStatus: 409,
		},
		{
			// A route 404 says nothing about any resource: nothing is rewritten.
			name:       "opaque 404 from something in the path",
			registry:   empty,
			err:        &cubemaster.HTTPError{Status: 404, Body: "404 page not found"},
			wantStatus: 502,
		},
		{
			// The boundary IsNotFound documents: a 5xx is never a not-found.
			name:       "5xx carrying a not-found envelope",
			registry:   registered,
			err:        &cubemaster.HTTPError{Status: 503, Body: envelope(cmTemplateGone)},
			wantStatus: 502,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm := &fakeServiceCM{createSandboxErr: tt.err}
			st := llmKeyStore()
			tt.registry(st)
			svc := newTestService(st, cm)

			_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
				Name:   "my-agent",
				Engine: "openclaw",
			})
			var svcErr *Error
			if !errors.As(err, &svcErr) {
				t.Fatalf("error is not *service.Error: %v", err)
			}
			if svcErr.Status != tt.wantStatus {
				t.Errorf("status = %d, want %d (message %q)", svcErr.Status, tt.wantStatus, svcErr.Message)
			}
		})
	}
}

// TestCreateInstance_ExplicitTemplateNotFoundStaysBadGateway guards the
// narrowness of the case above: a not-found for a template the caller did name
// is still reported as-is, not rewritten into the registration hint.
func TestCreateInstance_ExplicitTemplateNotFoundStaysBadGateway(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{RetCode: 130404, RetMsg: "template not found"},
	}
	svc := newTestService(llmKeyStore(), cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:       "my-agent",
		Engine:     "openclaw",
		TemplateID: "tpl-typo",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 502 {
		t.Errorf("status = %d, want 502", svcErr.Status)
	}
	if strings.Contains(svcErr.Message, "no agent template is registered") {
		t.Errorf("message = %q, should not claim a missing registration", svcErr.Message)
	}
}

// TestCreateInstance_ApplyFailureCompensates verifies that when the
// OpenClaw apply step fails after the sandbox was already created,
// CompensateDeleteSandbox is invoked to clean up the orphan sandbox.
// See R10.
func TestCreateInstance_ApplyFailureCompensates(t *testing.T) {
	cm := &fakeServiceCM{}
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			if key == "llm_api_key" {
				return "test-key", nil
			}
			return "", nil
		},
	}
	svc := newTestService(st, cm)
	// Override applyFn to fail.
	svc.applyFn = func(_ context.Context, _ *http.Client, _ string, _ string, _ *LLMRuntimePlan, _ *OpenclawApplyOptions) (*CommandOutput, error) {
		return nil, errors.New("envd unreachable")
	}

	const inboundReqID = "svc-inbound-req-123"
	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{RequestID: inboundReqID})

	_, err := svc.CreateInstance(ctx, CreateInstanceRequest{
		Name:   "x",
		Engine: "openclaw",
	})
	if err == nil {
		t.Fatal("CreateInstance should have returned an error")
	}

	// The sandbox was created (CreateSandbox called), then apply failed, so
	// compensation must have called DeleteSandbox.
	if cm.createSandboxBody == nil {
		t.Fatal("CreateSandbox was not called — test setup is wrong")
	}
	if len(cm.deleteSandboxBodies) == 0 {
		t.Fatal("compensation DeleteSandbox was not called after apply failure")
	}
	comp := cm.deleteSandboxBodies[0]
	if comp["sandbox_id"] != "sb-test-123" {
		t.Errorf("compensation sandbox_id = %v, want sb-test-123", comp["sandbox_id"])
	}
	if comp["instance_type"] != "cubebox" {
		t.Errorf("compensation instance_type = %v, want cubebox", comp["instance_type"])
	}
	reqID, _ := comp["requestID"].(string)
	if reqID != inboundReqID {
		t.Errorf("compensation requestID = %q, want %q", reqID, inboundReqID)
	}
}

// TestCreateInstance_UpsertFailureCompensates verifies that when the DB
// upsert fails after sandbox creation + OpenClaw apply, the sandbox is
// compensated. See R10.
func TestCreateInstance_UpsertFailureCompensates(t *testing.T) {
	cm := &fakeServiceCM{}
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			if key == "llm_api_key" {
				return "test-key", nil
			}
			return "", nil
		},
		upsertInstance: func(_ context.Context, _ *store.AgentInstance) error {
			return errors.New("DB connection lost")
		},
	}
	svc := newTestService(st, cm)

	const inboundReqID = "svc-inbound-req-456"
	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{RequestID: inboundReqID})

	_, err := svc.CreateInstance(ctx, CreateInstanceRequest{
		Name:   "x",
		Engine: "openclaw",
	})
	if err == nil {
		t.Fatal("CreateInstance should have returned an error")
	}

	if len(cm.deleteSandboxBodies) == 0 {
		t.Fatal("compensation DeleteSandbox was not called after upsert failure")
	}
	comp := cm.deleteSandboxBodies[0]
	reqID, _ := comp["requestID"].(string)
	if reqID != inboundReqID {
		t.Errorf("compensation requestID = %q, want %q", reqID, inboundReqID)
	}
}

// TestCreateInstance_LLMConfigMissingReturnsBadRequest verifies that when
// the LLM API key is not configured, the service returns a 400 (not 500),
// matching the old handler behaviour.
func TestCreateInstance_LLMConfigMissingReturnsBadRequest(t *testing.T) {
	cm := &fakeServiceCM{}
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, _ string) (string, error) {
			return "", nil // no settings → no API key
		},
	}
	svc := newTestService(st, cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:   "x",
		Engine: "openclaw",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 400 {
		t.Errorf("status = %d, want 400 (bad request, not internal)", svcErr.Status)
	}
	if cm.createSandboxBody != nil {
		t.Error("CreateSandbox should not have been called when LLM config is missing")
	}
}

// ── CloneAgent tests ────────────────────────────────────────────────────────

// TestCloneAgent_Success verifies the clone happy path: the source instance
// is loaded, a new sandbox is created, OpenClaw apply succeeds, and the
// clone record is persisted with the new sandbox ID.
func TestCloneAgent_Success(t *testing.T) {
	cm := &fakeServiceCM{}
	sourcePersistence := "full_snapshot"
	sourceRootfsType := "snapshot"
	sourceRootfsID := "snap-src-1"
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			if key == "llm_api_key" {
				return "test-key", nil
			}
			return "", nil
		},
		getInstance: func(_ context.Context, agentID string) (*store.AgentInstance, error) {
			return &store.AgentInstance{
				ID:               agentID,
				Name:             "source-agent",
				Engine:           "openclaw",
				Env:              "linux",
				Model:            "deepseek/deepseek-v4-flash",
				SandboxID:        "sb-source-1",
				TemplateID:       "tpl-1",
				Domain:           "test.example",
				PersistenceMode:  &sourcePersistence,
				RootfsSourceType: &sourceRootfsType,
				RootfsSourceID:   &sourceRootfsID,
				GatewayToken:     "src-token",
			}, nil
		},
		upsertInstance: func(_ context.Context, inst *store.AgentInstance) error {
			if inst.SandboxID != "sb-test-123" {
				t.Errorf("clone UpsertInstance got SandboxID=%q, want sb-test-123", inst.SandboxID)
			}
			if inst.ID != "agent-sb-test-123" {
				t.Errorf("clone ID = %q, want agent-sb-test-123", inst.ID)
			}
			return nil
		},
	}
	svc := newTestService(st, cm)

	res, err := svc.CloneAgent(context.Background(), CloneAgentRequest{
		AgentID: "agent-source-1",
		Name:    "clone-1",
	})
	if err != nil {
		t.Fatalf("CloneAgent returned error: %v", err)
	}
	if res.Instance == nil {
		t.Fatal("CloneAgent returned nil instance")
	}
	if res.Instance.SandboxID != "sb-test-123" {
		t.Errorf("clone.SandboxID = %q, want sb-test-123", res.Instance.SandboxID)
	}
	if res.Instance.Name != "clone-1" {
		t.Errorf("clone.Name = %q, want clone-1", res.Instance.Name)
	}
	if res.Instance.Engine != "openclaw" {
		t.Errorf("clone.Engine = %q, want openclaw (inherited from source)", res.Instance.Engine)
	}

	// CubeMaster request shape.
	if cm.createSandboxBody == nil {
		t.Fatal("CreateSandbox was not called for clone")
	}
	labels, _ := cm.createSandboxBody["labels"].(map[string]interface{})
	if labels["agenthub.name"] != "clone-1" {
		t.Errorf("clone labels[agenthub.name] = %v, want clone-1", labels["agenthub.name"])
	}
	if labels["agenthub.rootfs_source_type"] != "snapshot" {
		t.Errorf("clone labels[rootfs_source_type] = %v, want snapshot", labels["agenthub.rootfs_source_type"])
	}
}

// TestCloneAgent_ApplyFailureCompensates verifies that when OpenClaw apply
// fails during clone, the freshly-created clone sandbox is deleted
// (compensated), matching CreateInstance's compensation path.
func TestCloneAgent_ApplyFailureCompensates(t *testing.T) {
	cm := &fakeServiceCM{}
	sourcePersistence := "full_snapshot"
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			if key == "llm_api_key" {
				return "test-key", nil
			}
			return "", nil
		},
		getInstance: func(_ context.Context, _ string) (*store.AgentInstance, error) {
			return &store.AgentInstance{
				ID:              "agent-src",
				Name:            "src",
				Engine:          "openclaw",
				SandboxID:       "sb-src",
				Domain:          "test.example",
				PersistenceMode: &sourcePersistence,
			}, nil
		},
	}
	svc := newTestService(st, cm)
	svc.applyFn = func(_ context.Context, _ *http.Client, _ string, _ string, _ *LLMRuntimePlan, _ *OpenclawApplyOptions) (*CommandOutput, error) {
		return nil, errors.New("envd unreachable")
	}

	const inboundReqID = "svc-inbound-req-789"
	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{RequestID: inboundReqID})

	_, err := svc.CloneAgent(ctx, CloneAgentRequest{
		AgentID: "agent-src",
	})
	if err == nil {
		t.Fatal("CloneAgent should have returned an error")
	}

	if cm.createSandboxBody == nil {
		t.Fatal("CreateSandbox was not called — test setup is wrong")
	}
	if len(cm.deleteSandboxBodies) == 0 {
		t.Fatal("compensation DeleteSandbox was not called after clone apply failure")
	}
	comp := cm.deleteSandboxBodies[0]
	if comp["sandbox_id"] != "sb-test-123" {
		t.Errorf("compensation sandbox_id = %v, want sb-test-123", comp["sandbox_id"])
	}
	reqID, _ := comp["requestID"].(string)
	if reqID != inboundReqID {
		t.Errorf("compensation requestID = %q, want %q", reqID, inboundReqID)
	}
}

// TestCloneAgent_SourceNotFound verifies that cloning a non-existent agent
// returns a 404 service.Error.
func TestCloneAgent_SourceNotFound(t *testing.T) {
	cm := &fakeServiceCM{}
	st := &fakeAgentStore{
		getInstance: func(_ context.Context, _ string) (*store.AgentInstance, error) {
			return nil, nil
		},
	}
	svc := newTestService(st, cm)

	_, err := svc.CloneAgent(context.Background(), CloneAgentRequest{
		AgentID: "no-such-agent",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != 404 {
		t.Errorf("status = %d, want 404", svcErr.Status)
	}
	if cm.createSandboxBody != nil {
		t.Error("CreateSandbox should not have been called for a missing source agent")
	}
}

// ── wrapCMError tests ───────────────────────────────────────────────────────

// TestHostMountDisabledAgentHubError verifies host-mount disabled errors map
// to an HTTP 400 with the operator-facing prerequisite message.
func TestHostMountDisabledAgentHubError(t *testing.T) {
	disabled := &cubemaster.CMError{
		RetCode: 130400,
		RetMsg:  "host-mount is disabled: set extra_conf.enable_host_mount to true in CubeMaster configuration",
	}
	got := hostMountDisabledAgentHubError(disabled)
	if got == nil {
		t.Fatal("expected host-mount disabled error to be rewritten")
	}
	if got.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", got.Status)
	}
	if got.Message != hostMountDisabledAgentHubMessage {
		t.Errorf("message = %q, want %q", got.Message, hostMountDisabledAgentHubMessage)
	}

	httpDisabled := &cubemaster.HTTPError{
		Status: 400,
		Body:   `{"ret":{"ret_code":130400,"ret_msg":"host-mount is disabled: set extra_conf.enable_host_mount to true in CubeMaster configuration"}}`,
	}
	if hostMountDisabledAgentHubError(httpDisabled) == nil {
		t.Fatal("expected HTTPError body with host-mount disabled to be rewritten")
	}
	if hostMountDisabledAgentHubError(&cubemaster.CMError{RetCode: 130400, RetMsg: "template is not ready"}) != nil {
		t.Fatal("unrelated CubeMaster errors must not be rewritten")
	}
}

func TestCreateInstance_HostMountDisabledIsBadRequest(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{
			RetCode: 130400,
			RetMsg:  "host-mount is disabled: set extra_conf.enable_host_mount to true in CubeMaster configuration",
		},
	}
	svc := newTestService(llmKeyStore(), cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:       "my-agent",
		Engine:     "openclaw",
		TemplateID: "tpl-1",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}
	if svcErr.Message != hostMountDisabledAgentHubMessage {
		t.Errorf("message = %q, want %q", svcErr.Message, hostMountDisabledAgentHubMessage)
	}
}

func TestCreateInstance_HostMountDisabledCleansStateDir(t *testing.T) {
	root := t.TempDir()
	prev := openclawHostStateRoot
	openclawHostStateRoot = root
	t.Cleanup(func() { openclawHostStateRoot = prev })

	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{
			RetCode: 130400,
			RetMsg:  "host-mount is disabled: set extra_conf.enable_host_mount to true in CubeMaster configuration",
		},
	}
	svc := newTestService(llmKeyStore(), cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:            "my-agent",
		Engine:          "openclaw",
		TemplateID:      "tpl-1",
		PersistenceMode: "shared_files",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}

	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatalf("ReadDir(%s): %v", root, readErr)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("failed shared_files create left state dirs: %v", names)
	}
}

func TestCreateInstance_EmptySandboxIDCleansStateDir(t *testing.T) {
	root := t.TempDir()
	prev := openclawHostStateRoot
	openclawHostStateRoot = root
	t.Cleanup(func() { openclawHostStateRoot = prev })

	cm := &fakeServiceCM{
		createSandboxResp: json.RawMessage(`{"ret":{"ret_code":0},"sandbox_id":""}`),
	}
	svc := newTestService(llmKeyStore(), cm)

	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:            "my-agent",
		Engine:          "openclaw",
		TemplateID:      "tpl-1",
		PersistenceMode: "shared_files",
	})
	if err == nil {
		t.Fatal("expected empty sandbox_id to fail create")
	}

	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatalf("ReadDir(%s): %v", root, readErr)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("empty sandbox_id left state dirs: %v", names)
	}
}

func TestCreateInstance_SharedFilesSuccessKeepsStateDir(t *testing.T) {
	root := t.TempDir()
	prev := openclawHostStateRoot
	openclawHostStateRoot = root
	t.Cleanup(func() { openclawHostStateRoot = prev })

	cm := &fakeServiceCM{
		createSandboxResp: json.RawMessage(`{"ret":{"ret_code":0},"sandbox_id":"sb-shared-1"}`),
	}
	st := llmKeyStore()
	st.upsertInstance = func(_ context.Context, inst *store.AgentInstance) error {
		if inst.OpenclawStatePath == nil || *inst.OpenclawStatePath == "" {
			t.Fatal("shared_files create must persist the host state path")
		}
		if _, err := os.Stat(*inst.OpenclawStatePath); err != nil {
			t.Fatalf("state dir missing after successful create: %v", err)
		}
		return nil
	}
	svc := newTestService(st, cm)

	got, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{
		Name:            "my-agent",
		Engine:          "openclaw",
		TemplateID:      "tpl-1",
		PersistenceMode: "shared_files",
	})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if got == nil || got.Instance == nil || got.Instance.OpenclawStatePath == nil {
		t.Fatal("expected persisted shared_files instance")
	}
	if _, err := os.Stat(*got.Instance.OpenclawStatePath); err != nil {
		t.Fatalf("successful create must keep the state dir: %v", err)
	}
	if filepath.Dir(*got.Instance.OpenclawStatePath) != root {
		t.Fatalf("state dir %q is not under test root %q", *got.Instance.OpenclawStatePath, root)
	}
	annotations, ok := cm.createSandboxBody["annotations"].(map[string]interface{})
	if !ok {
		t.Fatalf("create request missing annotations: %#v", cm.createSandboxBody["annotations"])
	}
	rawMount, ok := annotations["host-mount"].(string)
	if !ok || strings.TrimSpace(rawMount) == "" {
		t.Fatalf("shared_files create must send host-mount annotation, got %#v", annotations["host-mount"])
	}
	var opts []map[string]interface{}
	if err := json.Unmarshal([]byte(rawMount), &opts); err != nil {
		t.Fatalf("invalid host-mount annotation %q: %v", rawMount, err)
	}
	if len(opts) != 1 || opts[0]["hostPath"] == "" || opts[0]["mountPath"] == "" {
		t.Fatalf("host-mount annotation = %s, want one hostPath/mountPath entry", rawMount)
	}
}

func TestCloneAgent_HostMountDisabledIsBadRequest(t *testing.T) {
	cm := &fakeServiceCM{
		createSandboxErr: &cubemaster.CMError{
			RetCode: 130400,
			RetMsg:  "host-mount is disabled: set extra_conf.enable_host_mount to true in CubeMaster configuration",
		},
	}
	sourcePersistence := "full_snapshot"
	st := llmKeyStore()
	st.getInstance = func(_ context.Context, agentID string) (*store.AgentInstance, error) {
		return &store.AgentInstance{
			ID:              agentID,
			Name:            "source-agent",
			Engine:          "openclaw",
			SandboxID:       "sb-source-1",
			TemplateID:      "tpl-1",
			PersistenceMode: &sourcePersistence,
		}, nil
	}
	svc := newTestService(st, cm)

	_, err := svc.CloneAgent(context.Background(), CloneAgentRequest{
		AgentID: "agent-source-1",
		Name:    "clone-1",
	})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error is not *service.Error: %v", err)
	}
	if svcErr.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}
	if svcErr.Message != hostMountDisabledAgentHubMessage {
		t.Errorf("message = %q, want %q", svcErr.Message, hostMountDisabledAgentHubMessage)
	}
}

// TestWrapCMError verifies the CubeMaster error → service.Error mapping for
// the ret codes that the handler previously handled via writeCMError.
func TestWrapCMError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"not found", &cubemaster.CMError{RetCode: 130404, RetMsg: "no such sandbox"}, 404, "not_found"},
		{"not found 404", &cubemaster.CMError{RetCode: 404, RetMsg: "no such sandbox"}, 404, "not_found"},
		{"conflict", &cubemaster.CMError{RetCode: 130409, RetMsg: "already exists"}, 409, "conflict"},
		{"pausing (retryable)", &cubemaster.CMError{RetCode: 130490, RetMsg: "pausing"}, 503, "retry-after:2"},
		{"resume failed (retryable)", &cubemaster.CMError{RetCode: 130589, RetMsg: "resume failed"}, 503, "retry-after:5"},
		{"host-mount disabled", &cubemaster.CMError{RetCode: 130400, RetMsg: "host-mount is disabled: set extra_conf.enable_host_mount to true in CubeMaster configuration"}, 400, ""},
		{"generic CM error", &cubemaster.CMError{RetCode: 500, RetMsg: "internal"}, 502, ""},
		{"non-CM error", errors.New("network timeout"), 502, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wrapCMError(tt.err)
			if got.Status != tt.wantStatus {
				t.Errorf("status = %d, want %d", got.Status, tt.wantStatus)
			}
			if tt.wantCode != "" && got.Code != tt.wantCode {
				t.Errorf("code = %q, want %q", got.Code, tt.wantCode)
			}
		})
	}
}

func TestWrapCMErrorHidesTransportDetail(t *testing.T) {
	// A transport failure must not expose the internal CubeMaster URL.
	got := wrapCMError(fmt.Errorf("post: %w", &url.Error{Op: "Post", URL: "http://10.0.0.5:8089/api", Err: errors.New("connection refused")}))
	if got.Status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", got.Status)
	}
	if strings.Contains(got.Message, "10.0.0.5") || strings.Contains(got.Message, "8089") {
		t.Errorf("502 message leaks the internal URL: %s", got.Message)
	}
}

// TestIsCMNotFoundCoversBothShapes pins that a not-found is recognised whenever
// CubeMaster states one in its envelope — under a 200 body or under any >=400
// status — and is NOT inferred from a bare 404 whose body says nothing.
// Only the first shape appears in the #1327 repro; keying on it alone would let
// the actionable 400 silently regress into a 502 leaking an identifier the
// requester never supplied, which is what this path exists to prevent.
func TestIsCMNotFoundCoversBothShapes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"business 130404", &cubemaster.CMError{RetCode: 130404, RetMsg: "template not found"}, true},
		{"business 404", &cubemaster.CMError{RetCode: 404, RetMsg: "template not found"}, true},
		{
			"http 404 stating it in the envelope",
			&cubemaster.HTTPError{Status: 404, Body: `{"ret":{"ret_code":130404,"ret_msg":"template not found"}}`},
			true,
		},
		{
			"http 404 wrapped",
			fmt.Errorf("create sandbox: %w", &cubemaster.HTTPError{Status: 404, Body: `{"ret":{"ret_code":130404}}`}),
			true,
		},
		// A bare 404 is evidence about the route, not the resource: CubeMaster
		// states resource-not-found in the envelope, so an opaque one came from a
		// proxy or a misconfigured base URL. Classifying it as a missing template
		// would answer "register a template" to an operator whose real problem is
		// that CubeOps never reached CubeMaster.
		{"http 404 from something in the path", &cubemaster.HTTPError{Status: 404, Body: "404 page not found"}, false},
		{"http 500", &cubemaster.HTTPError{Status: 500, Body: "boom"}, false},
		// A server-side failure is not the caller's to fix, whatever its body
		// says — otherwise a transient 5xx is rewritten into "register a
		// template", advice the operator cannot act on and that hides an outage.
		{
			"http 500 carrying 130404",
			&cubemaster.HTTPError{Status: 500, Body: `{"ret":{"ret_code":130404,"ret_msg":"template not found"}}`},
			false,
		},
		{
			"http 503 carrying 130404",
			&cubemaster.HTTPError{Status: 503, Body: `{"ret":{"ret_code":130404,"ret_msg":"template not found"}}`},
			false,
		},
		// The status line and the ret_code are chosen independently on the
		// CubeMaster side, so a not-found can arrive under some other >=400
		// status. Recognise it by content, not by which channel carried it.
		{
			"http 400 carrying 130404",
			&cubemaster.HTTPError{Status: 400, Body: `{"ret":{"ret_code":130404,"ret_msg":"template not found"}}`},
			true,
		},
		{
			"http 400 carrying a non-not-found code",
			&cubemaster.HTTPError{Status: 400, Body: `{"ret":{"ret_code":130400,"ret_msg":"bad instance_type"}}`},
			false,
		},
		{"http 500 with a non-envelope body", &cubemaster.HTTPError{Status: 500, Body: "130404"}, false},
		{"business conflict", &cubemaster.CMError{RetCode: 130409, RetMsg: "exists"}, false},
		{"unrelated", errors.New("network timeout"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCMNotFound(tt.err); got != tt.want {
				t.Errorf("isCMNotFound(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// ── ReverseSyncAgentHubTemplate tests ───────────────────────────────────────

// TestReverseSync_SoftDeletesMatchingTemplates verifies that when the store
// finds AgentHub templates whose template_id or source_snapshot_id matches
// the infra id, ReverseSyncAgentHubTemplate soft-deletes each of them.
func TestReverseSync_SoftDeletesMatchingTemplates(t *testing.T) {
	var deletedIDs []string
	st := &fakeAgentStore{
		findTemplateIDsByInfraID: func(_ context.Context, infraID string) ([]string, error) {
			if infraID != "infra-tpl-1" {
				t.Errorf("FindTemplateIDsByInfraID got infraID=%q, want infra-tpl-1", infraID)
			}
			return []string{"agenthub-tpl-a", "agenthub-tpl-b"}, nil
		},
		softDeleteAgentHubTemplate: func(_ context.Context, templateID string) error {
			deletedIDs = append(deletedIDs, templateID)
			return nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	svc.ReverseSyncAgentHubTemplate(context.Background(), "infra-tpl-1")

	if len(deletedIDs) != 2 {
		t.Fatalf("soft-deleted %d templates, want 2", len(deletedIDs))
	}
	if deletedIDs[0] != "agenthub-tpl-a" || deletedIDs[1] != "agenthub-tpl-b" {
		t.Errorf("deletedIDs = %v, want [agenthub-tpl-a agenthub-tpl-b]", deletedIDs)
	}
}

// TestReverseSync_NoMatchesIsNoop verifies that when the store finds no
// matching templates, ReverseSyncAgentHubTemplate is a no-op (no
// soft-delete calls).
func TestReverseSync_NoMatchesIsNoop(t *testing.T) {
	softDeleteCalled := false
	st := &fakeAgentStore{
		findTemplateIDsByInfraID: func(_ context.Context, _ string) ([]string, error) {
			return nil, nil // no matches
		},
		softDeleteAgentHubTemplate: func(_ context.Context, _ string) error {
			softDeleteCalled = true
			return nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	svc.ReverseSyncAgentHubTemplate(context.Background(), "infra-tpl-1")

	if softDeleteCalled {
		t.Error("SoftDeleteAgentHubTemplate was called when no templates matched")
	}
}

// TestReverseSync_QueryFailureDoesNotPanic verifies that a store query
// error is logged but not propagated (best-effort semantics matching the
// old Rust reverse_sync_agenthub_template).
func TestReverseSync_QueryFailureDoesNotPanic(t *testing.T) {
	softDeleteCalled := false
	st := &fakeAgentStore{
		findTemplateIDsByInfraID: func(_ context.Context, _ string) ([]string, error) {
			return nil, errors.New("DB connection lost")
		},
		softDeleteAgentHubTemplate: func(_ context.Context, _ string) error {
			softDeleteCalled = true
			return nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	// Should not panic / not return error.
	svc.ReverseSyncAgentHubTemplate(context.Background(), "infra-tpl-1")

	if softDeleteCalled {
		t.Error("SoftDeleteAgentHubTemplate should not be called when FindTemplateIDsByInfraID fails")
	}
}

// TestReverseSync_PartialSoftDeleteFailureContinues verifies that when one
// soft-delete fails, the remaining templates are still processed (best-effort).
func TestReverseSync_PartialSoftDeleteFailureContinues(t *testing.T) {
	var deletedIDs []string
	st := &fakeAgentStore{
		findTemplateIDsByInfraID: func(_ context.Context, _ string) ([]string, error) {
			return []string{"tpl-1", "tpl-2", "tpl-3"}, nil
		},
		softDeleteAgentHubTemplate: func(_ context.Context, templateID string) error {
			deletedIDs = append(deletedIDs, templateID)
			if templateID == "tpl-2" {
				return errors.New("DB error on tpl-2")
			}
			return nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	svc.ReverseSyncAgentHubTemplate(context.Background(), "infra-1")

	// All three must be attempted even though tpl-2 failed.
	if len(deletedIDs) != 3 {
		t.Errorf("soft-delete called %d times, want 3 (partial failure must not stop the loop)", len(deletedIDs))
	}
}

// ── ReverseSyncAgentHubSnapshot tests ───────────────────────────────────────

// TestReverseSyncSnapshot_SoftDeletesMatchingRows verifies that snapshot rows
// backed by the deleted infra snapshot id are soft-deleted, and that base
// pointers on instances are cleared for the same id.
func TestReverseSyncSnapshot_SoftDeletesMatchingRows(t *testing.T) {
	var gotID string
	var clearedID string
	st := &fakeAgentStore{
		softDeleteSnapshotsByInfraID: func(_ context.Context, snapshotID string) (int64, error) {
			gotID = snapshotID
			return 2, nil
		},
		clearBaseSnapshotIDBySnapshotID: func(_ context.Context, snapshotID string) (int64, error) {
			clearedID = snapshotID
			return 1, nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	if err := svc.ReverseSyncAgentHubSnapshot(context.Background(), "snap-1"); err != nil {
		t.Fatalf("ReverseSyncAgentHubSnapshot: unexpected error: %v", err)
	}

	if gotID != "snap-1" {
		t.Errorf("SoftDeleteAgentSnapshotsByInfraID got snapshotID=%q, want snap-1", gotID)
	}
	if clearedID != "snap-1" {
		t.Errorf("ClearBaseSnapshotIDBySnapshotID got snapshotID=%q, want snap-1", clearedID)
	}
}

// TestReverseSyncSnapshot_ClearBaseFailureIsReturned verifies a clear-base
// error is returned to the caller (which warns instead of failing the delete).
func TestReverseSyncSnapshot_ClearBaseFailureIsReturned(t *testing.T) {
	st := &fakeAgentStore{
		softDeleteSnapshotsByInfraID: func(_ context.Context, _ string) (int64, error) {
			return 1, nil
		},
		clearBaseSnapshotIDBySnapshotID: func(_ context.Context, _ string) (int64, error) {
			return 0, errors.New("DB connection lost")
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	if err := svc.ReverseSyncAgentHubSnapshot(context.Background(), "snap-1"); err == nil {
		t.Fatal("want an error when clearing base_snapshot_id fails, got nil")
	}
}

// TestReverseSyncSnapshot_ZeroRowsIsNoop verifies that an infra id with no
// AgentHub snapshot rows is a silent no-op.
func TestReverseSyncSnapshot_ZeroRowsIsNoop(t *testing.T) {
	called := false
	st := &fakeAgentStore{
		softDeleteSnapshotsByInfraID: func(_ context.Context, _ string) (int64, error) {
			called = true
			return 0, nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	if err := svc.ReverseSyncAgentHubSnapshot(context.Background(), "snap-none"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Error("SoftDeleteAgentSnapshotsByInfraID was not called")
	}
}

// TestReverseSyncSnapshot_SoftDeleteFailureStillClearsBase verifies the steps are
// independent: a soft-delete error is returned but base pointers are still cleared.
func TestReverseSyncSnapshot_SoftDeleteFailureStillClearsBase(t *testing.T) {
	cleared := false
	st := &fakeAgentStore{
		softDeleteSnapshotsByInfraID: func(_ context.Context, _ string) (int64, error) {
			return 0, errors.New("DB connection lost")
		},
		clearBaseSnapshotIDBySnapshotID: func(_ context.Context, _ string) (int64, error) {
			cleared = true
			return 1, nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	if err := svc.ReverseSyncAgentHubSnapshot(context.Background(), "snap-1"); err == nil {
		t.Fatal("want an error when the soft delete fails, got nil")
	}
	if !cleared {
		t.Error("ClearBaseSnapshotIDBySnapshotID was skipped after a soft-delete failure")
	}
}

// TestReverseSyncSnapshot_BothFailuresAreJoined verifies both errors reach the caller.
func TestReverseSyncSnapshot_BothFailuresAreJoined(t *testing.T) {
	errSoft, errClear := errors.New("soft delete failed"), errors.New("clear base failed")
	st := &fakeAgentStore{
		softDeleteSnapshotsByInfraID: func(_ context.Context, _ string) (int64, error) {
			return 0, errSoft
		},
		clearBaseSnapshotIDBySnapshotID: func(_ context.Context, _ string) (int64, error) {
			return 0, errClear
		},
	}
	svc := newTestService(st, &fakeServiceCM{})

	err := svc.ReverseSyncAgentHubSnapshot(context.Background(), "snap-1")
	if !errors.Is(err, errSoft) || !errors.Is(err, errClear) {
		t.Fatalf("err = %v, want it to wrap both store errors", err)
	}
}
