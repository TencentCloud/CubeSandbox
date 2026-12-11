// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
)

func transportErr() error {
	return &url.Error{Op: "Post", URL: "http://10.0.0.5:8089/cube/sandbox", Err: errors.New("connection refused")}
}

func envdTransportErr() error {
	return &url.Error{Op: "Post", URL: "http://127.0.0.1:19998/process.Process/Start", Err: errors.New("connection refused")}
}

func requireHidden(t *testing.T, err error, status int, message string, cause error) {
	t.Helper()
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error = %v, want *service.Error", err)
	}
	if svcErr.Status != status {
		t.Errorf("status = %d, want %d", svcErr.Status, status)
	}
	if svcErr.Message != message {
		t.Errorf("message = %q, want %q", svcErr.Message, message)
	}
	for _, leak := range []string{"10.0.0.5", "8089", "19998", "http://", "dial tcp"} {
		if strings.Contains(svcErr.Message, leak) {
			t.Errorf("message leaks %q: %s", leak, svcErr.Message)
		}
	}
	if cause != nil && !errors.Is(err, cause) {
		t.Errorf("cause was dropped: %v", err)
	}
}

func TestCreateInstanceTransportFailureHidesURL(t *testing.T) {
	cause := transportErr()
	svc := newTestService(llmKeyStore(), &fakeServiceCM{createSandboxErr: cause})
	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{Name: "x", Engine: "openclaw"})
	requireHidden(t, err, http.StatusBadGateway, "cubemaster unavailable", cause)
}

func TestCreateInstanceDBOutageIsNotBadRequest(t *testing.T) {
	dbDown := errors.New("dial tcp 10.0.0.5:3306: connect: connection refused")
	st := &fakeAgentStore{
		getSetting: func(context.Context, string) (string, error) { return "", dbDown },
	}
	_, err := newTestService(st, &fakeServiceCM{}).CreateInstance(context.Background(), CreateInstanceRequest{Name: "x", Engine: "openclaw"})
	requireHidden(t, err, http.StatusInternalServerError, "failed to read LLM config", dbDown)
}

func TestCreateInstanceBadBaseURLIsBadRequest(t *testing.T) {
	st := &fakeAgentStore{
		getSetting: func(_ context.Context, key string) (string, error) {
			switch key {
			case "llm_api_key":
				return "test-key", nil
			case "llm_base_url":
				return "ftp://files.example/v1", nil
			default:
				return "", nil
			}
		},
	}
	_, err := newTestService(st, &fakeServiceCM{}).CreateInstance(context.Background(), CreateInstanceRequest{Name: "x", Engine: "openclaw"})
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error = %v, want *service.Error", err)
	}
	if svcErr.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}
	if !strings.Contains(svcErr.Message, "http or https") {
		t.Errorf("message = %q, want the URL scheme reason", svcErr.Message)
	}
}

func runningInstance() *store.AgentInstance {
	return &store.AgentInstance{ID: "agent-1", SandboxID: "sb-1", Domain: "cube.app", Engine: "openclaw"}
}

func TestSandboxActionTransportFailureHidesURL(t *testing.T) {
	cause := transportErr()
	st := &fakeAgentStore{getInstance: func(context.Context, string) (*store.AgentInstance, error) { return runningInstance(), nil }}
	_, err := newTestService(st, &fakeServiceCM{updateSandboxErr: cause}).SandboxAction(context.Background(), "agent-1", "pause")
	requireHidden(t, err, http.StatusBadGateway, "cubemaster unavailable", cause)
}

func TestCreateSnapshotTransportFailureHidesURL(t *testing.T) {
	cause := transportErr()
	st := &fakeAgentStore{getInstance: func(context.Context, string) (*store.AgentInstance, error) { return runningInstance(), nil }}
	_, err := newTestService(st, &fakeServiceCM{createSnapshotErr: cause}).CreateSnapshot(context.Background(), CreateSnapshotRequest{AgentID: "agent-1"})
	requireHidden(t, err, http.StatusBadGateway, "cubemaster unavailable", cause)
}

func TestCloneTransportFailureHidesURL(t *testing.T) {
	cause := transportErr()
	st := llmKeyStore()
	st.getInstance = func(context.Context, string) (*store.AgentInstance, error) { return runningInstance(), nil }
	_, err := newTestService(st, &fakeServiceCM{createSandboxErr: cause}).CloneAgent(context.Background(), CloneAgentRequest{AgentID: "agent-1"})
	requireHidden(t, err, http.StatusBadGateway, "cubemaster unavailable", cause)
}

func TestEnvdFailuresHideProxyURL(t *testing.T) {
	cause := envdTransportErr()
	st := llmKeyStore()
	st.getInstance = func(context.Context, string) (*store.AgentInstance, error) { return runningInstance(), nil }
	svc := newTestService(st, &fakeServiceCM{})
	svc.restartFn = func(*store.AgentInstance) (*CommandOutput, error) { return nil, cause }
	svc.upgradeFn = func(*store.AgentInstance) (*CommandOutput, error) { return nil, cause }
	svc.applyFn = func(context.Context, *http.Client, string, string, *LLMRuntimePlan, *OpenclawApplyOptions) (*CommandOutput, error) {
		return nil, cause
	}

	_, err := svc.RestartAgent(context.Background(), "agent-1")
	requireHidden(t, err, http.StatusBadGateway, "failed to restart: sandbox runtime unavailable", cause)

	_, err = svc.UpgradeAgent(context.Background(), "agent-1")
	requireHidden(t, err, http.StatusBadGateway, "failed to upgrade: sandbox runtime unavailable", cause)

	_, err = svc.UpdateWecomConfig(context.Background(), "agent-1", "bot", "secret")
	requireHidden(t, err, http.StatusBadGateway, "failed to apply WeCom config to running agent: sandbox runtime unavailable", cause)
}

func TestCreateInstanceApplyFailureHidesProxyURL(t *testing.T) {
	cause := envdTransportErr()
	svc := newTestService(llmKeyStore(), &fakeServiceCM{})
	svc.applyFn = func(context.Context, *http.Client, string, string, *LLMRuntimePlan, *OpenclawApplyOptions) (*CommandOutput, error) {
		return nil, cause
	}
	_, err := svc.CreateInstance(context.Background(), CreateInstanceRequest{Name: "x", Engine: "openclaw"})
	requireHidden(t, err, http.StatusBadGateway, "failed to apply OpenClaw config: sandbox runtime unavailable", cause)
}

func TestRollbackRestartFailureHidesProxyURL(t *testing.T) {
	cause := envdTransportErr()
	kind := "agenthub_state"
	source := "/no/such/snapshot-state"
	active := "/no/such/active-state"
	st := &fakeAgentStore{
		getInstance: func(context.Context, string) (*store.AgentInstance, error) {
			inst := runningInstance()
			inst.OpenclawStatePath = &active
			return inst, nil
		},
		getAgentSnapshot: func(context.Context, string, string) (*store.AgentSnapshot, error) {
			return &store.AgentSnapshot{SnapshotKind: &kind, OpenclawStateSnapshotPath: &source}, nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})
	svc.restartFn = func(*store.AgentInstance) (*CommandOutput, error) { return nil, cause }
	err := svc.RollbackAgent(context.Background(), "agent-1", "snap-1")
	requireHidden(t, err, http.StatusBadGateway, "OpenClaw restart failed after state restore: sandbox runtime unavailable", cause)
}

func TestRecoverAgentMissingStatePathIsConflict(t *testing.T) {
	kind := "agenthub_state"
	st := &fakeAgentStore{
		getInstance:           func(context.Context, string) (*store.AgentInstance, error) { return runningInstance(), nil },
		latestHealthySnapshot: func(context.Context, string) (string, error) { return "snap-1", nil },
		getAgentSnapshot: func(context.Context, string, string) (*store.AgentSnapshot, error) {
			return &store.AgentSnapshot{SnapshotKind: &kind}, nil
		},
	}
	svc := newTestService(st, &fakeServiceCM{})
	svc.restartFn = func(*store.AgentInstance) (*CommandOutput, error) {
		return nil, errors.New("openclaw down")
	}
	_, err := svc.RecoverAgent(context.Background(), "agent-1")
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error = %v, want *service.Error", err)
	}
	if svcErr.Status != http.StatusConflict {
		t.Errorf("status = %d, want 409", svcErr.Status)
	}
	if !strings.Contains(svcErr.Message, "no OpenClaw state path") {
		t.Errorf("message = %q, want the missing-path reason", svcErr.Message)
	}
}

func TestRecoverAgentPostRollbackRestartHidesProxyURL(t *testing.T) {
	cause := envdTransportErr()
	st := &fakeAgentStore{
		getInstance:           func(context.Context, string) (*store.AgentInstance, error) { return runningInstance(), nil },
		latestHealthySnapshot: func(context.Context, string) (string, error) { return "snap-1", nil },
	}
	svc := newTestService(st, &fakeServiceCM{})
	svc.restartFn = func(*store.AgentInstance) (*CommandOutput, error) { return nil, cause }
	_, err := svc.RecoverAgent(context.Background(), "agent-1")
	requireHidden(t, err, http.StatusBadGateway, "OpenClaw restart failed after rollback: sandbox runtime unavailable", cause)
}

func TestWrapCMErrorKeepsTransportCause(t *testing.T) {
	cause := transportErr()
	got := wrapCMError(cause)
	if got.Message != "cubemaster unavailable" {
		t.Errorf("message = %q", got.Message)
	}
	if !errors.Is(got, cause) {
		t.Error("wrapCMError dropped the transport error")
	}
}
