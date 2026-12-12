// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	nmhandler "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/handler"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// fakeClusterNodeService is a stub nmhandler.NodeService for cluster handler tests.
type fakeClusterNodeService struct {
	setNodeLabel          func(ctx context.Context, nodeID string, labels map[string]string) error
	replaceNodeLabel      func(ctx context.Context, nodeID string, labels map[string]string) error
	deleteNodeLabel       func(ctx context.Context, nodeID, key string) error
	listNodes             func(ctx context.Context) ([]*model.NodeSnapshot, error)
	getNode               func(ctx context.Context, nodeID string) (*model.NodeSnapshot, error)
	getVersionMatrix      func(ctx context.Context) (*model.VersionMatrix, error)
	listOperations        func(ctx context.Context, nodeID string, limit int) ([]model.NodeOperation, error)
	listOperationsByTypes func(ctx context.Context, nodeID string, types []string, limit int) ([]model.NodeOperation, error)
}

func (f *fakeClusterNodeService) RegisterNode(ctx context.Context, req *model.RegisterNodeRequest) (*model.NodeSnapshot, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) UpdateNodeStatus(ctx context.Context, nodeID string, req *model.UpdateNodeStatusRequest) (*model.NodeSnapshot, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetNode(ctx context.Context, nodeID string) (*model.NodeSnapshot, error) {
	return f.getNode(ctx, nodeID)
}
func (f *fakeClusterNodeService) ListNodes(ctx context.Context) ([]*model.NodeSnapshot, error) {
	return f.listNodes(ctx)
}
func (f *fakeClusterNodeService) UpdateNodeLabels(ctx context.Context, nodeID string, labels map[string]string, operator string) error {
	if f.setNodeLabel != nil {
		return f.setNodeLabel(ctx, nodeID, labels)
	}
	return errors.New("not implemented")
}

func (f *fakeClusterNodeService) ReplaceNodeLabels(ctx context.Context, nodeID string, labels map[string]string, operator string) error {
	if f.replaceNodeLabel != nil {
		return f.replaceNodeLabel(ctx, nodeID, labels)
	}
	return errors.New("not implemented")
}
func (f *fakeClusterNodeService) DeleteNodeLabel(ctx context.Context, nodeID, key, operator string) error {
	if f.deleteNodeLabel != nil {
		return f.deleteNodeLabel(ctx, nodeID, key)
	}
	return errors.New("not implemented")
}
func (f *fakeClusterNodeService) SetNodeSchedulingDisabled(ctx context.Context, nodeID string, disabled bool, operator, detail string) (*model.NodeSnapshot, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetVersionMatrix(ctx context.Context) (*model.VersionMatrix, error) {
	return f.getVersionMatrix(ctx)
}
func (f *fakeClusterNodeService) ListOperations(ctx context.Context, nodeID string, limit int) ([]model.NodeOperation, error) {
	if f.listOperations != nil {
		return f.listOperations(ctx, nodeID, limit)
	}
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ListOperationsByTypes(ctx context.Context, nodeID string, types []string, limit int) ([]model.NodeOperation, error) {
	if f.listOperationsByTypes != nil {
		return f.listOperationsByTypes(ctx, nodeID, types, limit)
	}
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) MarkNodeDown(context.Context, string, string) (*service.NodeDispositionState, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeClusterNodeService) RecoverNode(context.Context, string, string) (*service.NodeDispositionState, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeClusterNodeService) DestroyNodeSandboxes(context.Context, string, string, []string) (json.RawMessage, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeClusterNodeService) EvacuateNode(context.Context, string, string, service.EvacuateNodeOptions) (json.RawMessage, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeClusterNodeService) DeleteNode(ctx context.Context, nodeID string, force bool) (*model.NodeSnapshot, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetNodeQuotaView(ctx context.Context, nodeID string) (*model.QuotaView, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ApplyQuotaPatch(ctx context.Context, nodeID string, patch *model.QuotaSpecPatch, operator string) (*model.QuotaView, *model.PushResult, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetOpsAgentSpec(ctx context.Context, nodeID string) (*model.OpsAgentSpecResponse, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetClusterQuotaDefaults(ctx context.Context) (*model.ClusterQuotaDefaults, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) SetClusterQuotaDefaults(ctx context.Context, ratio *float64, operator string) (*model.ClusterQuotaDefaults, *model.QuotaPropagation, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetGlobalEgressView(context.Context) (*model.GlobalEgressView, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ReplaceGlobalEgressPolicy(context.Context, *model.GlobalEgressReplaceRequest, string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) PatchGlobalEgressPolicy(context.Context, *model.GlobalEgressPatchRequest, string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ResetGlobalEgressPolicy(context.Context, string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetOpsAgentGlobalEgressSpec(context.Context, string) (*model.OpsAgentGlobalEgressSpecResponse, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ListGlobalEgressHistory(context.Context, int) ([]model.GlobalEgressHistoryEntry, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) CreateMachineType(context.Context, *model.CreateMachineTypeRequest, string) (*model.MachineTypeView, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) UpdateMachineType(context.Context, string, *model.UpdateMachineTypeRequest, string) (*model.MachineTypeView, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) DeleteMachineType(context.Context, string, bool, string) error {
	return errors.New("not implemented")
}
func (f *fakeClusterNodeService) GetMachineType(context.Context, string) (*model.MachineTypeView, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ListMachineTypes(context.Context) ([]*model.MachineTypeView, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) SetNodeMachineType(context.Context, string, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeClusterNodeService) ClearNodeMachineType(context.Context, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeClusterNodeService) BindMachineTypeNodes(context.Context, string, []string, string) (*model.MachineTypeBindResult, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) UnbindMachineTypeNodes(context.Context, string, []string, string) (*model.MachineTypeBindResult, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeClusterNodeService) ReplaceMachineTypeNodes(context.Context, string, []string, string) (*model.MachineTypeBindResult, error) {
	return nil, errors.New("not implemented")
}

func newClusterRouter(t *testing.T, cm CubeMasterClient, svc nmhandler.NodeService) *gin.Engine {
	t.Helper()
	r := gin.New()
	h := NewClusterHandler(cm).WithNodeService(svc)
	g := r.Group("/api/v1")
	h.Register(g)
	return r
}

func testNodes() []*model.NodeSnapshot {
	return []*model.NodeSnapshot{
		{NodeID: "n-1", HostIP: "10.0.0.1", InstanceType: "cubebox", Healthy: true,
			Capacity: model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192}, MaxMvmNum: 10},
		{NodeID: "n-2", HostIP: "10.0.0.2", InstanceType: "cubebox", Healthy: false,
			Capacity: model.ResourceSnapshot{MilliCPU: 2000, MemoryMB: 4096}, MaxMvmNum: 5},
	}
}

func TestCluster_Overview_Success(t *testing.T) {
	cm := &fakeCM{
		listSandboxes: func(_ context.Context) (json.RawMessage, error) {
			return raw(`{"data": []}`), nil
		},
	}
	svc := &fakeClusterNodeService{
		listNodes: func(_ context.Context) ([]*model.NodeSnapshot, error) {
			return testNodes(), nil
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/cluster/overview")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var ov map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	if ov["nodeCount"] != float64(2) {
		t.Errorf("nodeCount = %v, want 2", ov["nodeCount"])
	}
	if ov["healthyNodes"] != float64(1) {
		t.Errorf("healthyNodes = %v, want 1", ov["healthyNodes"])
	}
}

func TestCluster_Overview_UsesExactSandboxResources(t *testing.T) {
	cm := &fakeCM{
		listSandboxes: func(_ context.Context) (json.RawMessage, error) {
			return raw(`{"data": [{
				"host_ip": "10.0.0.1", "status": 1,
				"cpu_count": 0, "memory_mb": 525,
				"cpu_milli": 100, "memory_mib": 500
			}]}`), nil
		},
	}
	svc := &fakeClusterNodeService{
		listNodes: func(_ context.Context) ([]*model.NodeSnapshot, error) {
			return []*model.NodeSnapshot{{
				NodeID: "n-1", HostIP: "10.0.0.1", InstanceType: "cubebox", Healthy: true,
				Capacity:  model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
				MaxMvmNum: 10,
			}}, nil
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/cluster/overview")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var ov map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	// fetchUsedResources must prefer the exact cpu_milli/memory_mib fields
	// (100 / 500) over the lossy cpu_count*1000 (0) / memory_mb (525), so
	// sub-core CPU and binary memory are counted correctly in cluster usage.
	if ov["allocatableCpuMilli"] != float64(3900) {
		t.Errorf("allocatableCpuMilli = %v, want 3900", ov["allocatableCpuMilli"])
	}
	if ov["allocatableMemoryMB"] != float64(7692) {
		t.Errorf("allocatableMemoryMB = %v, want 7692", ov["allocatableMemoryMB"])
	}
}

func TestCluster_Overview_ServiceError(t *testing.T) {
	cm := &fakeCM{}
	svc := &fakeClusterNodeService{
		listNodes: func(_ context.Context) ([]*model.NodeSnapshot, error) {
			return nil, errors.New("db down")
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/cluster/overview")
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestCluster_ListNodes_Success(t *testing.T) {
	cm := &fakeCM{
		listSandboxes: func(_ context.Context) (json.RawMessage, error) {
			return raw(`{"data": []}`), nil
		},
	}
	svc := &fakeClusterNodeService{
		listNodes: func(_ context.Context) ([]*model.NodeSnapshot, error) {
			return testNodes(), nil
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/nodes")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var nodes []map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &nodes); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	if len(nodes) != 2 {
		t.Errorf("len(nodes) = %d, want 2", len(nodes))
	}
	if nodes[0]["nodeID"] != "n-1" {
		t.Errorf("nodes[0].nodeID = %v, want n-1", nodes[0]["nodeID"])
	}
}

func TestCluster_GetNode_NotFound(t *testing.T) {
	cm := &fakeCM{}
	svc := &fakeClusterNodeService{
		getNode: func(_ context.Context, _ string) (*model.NodeSnapshot, error) {
			return nil, errors.New("not found")
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/nodes/ghost")
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404; body=%s", w.Code, w.Body.String())
	}
}

func TestCluster_Versions_Success(t *testing.T) {
	cm := &fakeCM{}
	svc := &fakeClusterNodeService{
		getVersionMatrix: func(_ context.Context) (*model.VersionMatrix, error) {
			return &model.VersionMatrix{
				ControlPlane: map[string]string{"cubemaster": "v0.6.0"},
			}, nil
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/cluster/versions")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	cp, ok := resp["control_plane"].(map[string]interface{})
	if !ok || cp["cubemaster"] != "v0.6.0" {
		t.Errorf("unexpected versions response: %v", resp)
	}
}

func TestCluster_Versions_Error_ReturnsEmptyShell(t *testing.T) {
	cm := &fakeCM{}
	svc := &fakeClusterNodeService{
		getVersionMatrix: func(_ context.Context) (*model.VersionMatrix, error) {
			return nil, errors.New("db down")
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/cluster/versions")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (Versions returns empty shell on error)", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	if _, ok := resp["controlPlane"]; !ok {
		t.Errorf("expected controlPlane key in empty shell: %v", resp)
	}
}

func TestCluster_ListOperations_FiltersQuotaOps(t *testing.T) {
	cm := &fakeCM{}
	svc := &fakeClusterNodeService{
		listOperations: func(_ context.Context, _ string, _ int) ([]model.NodeOperation, error) {
			return []model.NodeOperation{
				{ID: 1, NodeID: "n-1", Type: "isolate", Operator: "a"},
				{ID: 2, NodeID: "n-1", Type: model.OpSetQuota, Operator: "a"},
				{ID: 3, NodeID: "n-1", Type: model.OpSetClusterQuota, Operator: "a"},
				{ID: 4, NodeID: "n-1", Type: "unisolate", Operator: "a"},
			}, nil
		},
	}
	r := newClusterRouter(t, cm, svc)

	w := httptestRecorder(t, r, "GET", "/api/v1/nodes/n-1/operations")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var ops []model.NodeOperation
	if err := json.Unmarshal(w.Body.Bytes(), &ops); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, w.Body.String())
	}
	if len(ops) != 2 {
		t.Fatalf("expected 2 ops after filtering quota types, got %d: %+v", len(ops), ops)
	}
	for _, op := range ops {
		if op.Type == model.OpSetQuota || op.Type == model.OpSetClusterQuota {
			t.Errorf("quota op %q must be filtered out", op.Type)
		}
	}
}

func TestCluster_LabelsRoutes(t *testing.T) {
	var gotMethod string
	var gotLabels map[string]string
	var gotKey string
	svc := &fakeClusterNodeService{
		listNodes: func(context.Context) ([]*model.NodeSnapshot, error) { return testNodes(), nil },
		setNodeLabel: func(_ context.Context, _ string, labels map[string]string) error {
			gotMethod, gotLabels = http.MethodPatch, labels
			return nil
		},
		replaceNodeLabel: func(_ context.Context, _ string, labels map[string]string) error {
			gotMethod, gotLabels = http.MethodPut, labels
			return nil
		},
		deleteNodeLabel: func(_ context.Context, _, key string) error {
			gotMethod, gotKey = http.MethodDelete, key
			return nil
		},
	}
	r := newClusterRouter(t, &fakeCM{}, svc)

	body := `{"labels":{"team":"infra"}}`
	w := httptestRecorder(t, r, http.MethodPatch, "/api/v1/nodes/n-1/labels", body)
	if w.Code != http.StatusNoContent || gotMethod != http.MethodPatch || gotLabels["team"] != "infra" {
		t.Fatalf("patch: code=%d method=%s labels=%v body=%s", w.Code, gotMethod, gotLabels, w.Body.String())
	}

	w = httptestRecorder(t, r, http.MethodPut, "/api/v1/nodes/n-1/labels", body)
	if w.Code != http.StatusNoContent || gotMethod != http.MethodPut {
		t.Fatalf("put: code=%d method=%s body=%s", w.Code, gotMethod, w.Body.String())
	}

	// Label keys contain '/', so delete must travel as a query parameter.
	w = httptestRecorder(t, r, http.MethodDelete,
		"/api/v1/nodes/n-1/labels?key=cube.cubesandbox.io%2Fmachine-type", "")
	if w.Code != http.StatusNoContent || gotKey != "cube.cubesandbox.io/machine-type" {
		t.Fatalf("delete: code=%d key=%q body=%s", w.Code, gotKey, w.Body.String())
	}

	// A delete without a key must be rejected up front, not silently succeed.
	w = httptestRecorder(t, r, http.MethodDelete, "/api/v1/nodes/n-1/labels", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("delete without key: code=%d, want 400 body=%s", w.Code, w.Body.String())
	}
}

func TestCluster_LabelRoutesErrorMapping(t *testing.T) {
	svc := &fakeClusterNodeService{
		listNodes: func(context.Context) ([]*model.NodeSnapshot, error) { return testNodes(), nil },
		setNodeLabel: func(_ context.Context, nodeID string, _ map[string]string) error {
			if nodeID == "missing" {
				return store.ErrNotFound
			}
			return fmt.Errorf("%w: bad label", service.ErrInvalidLabel)
		},
		deleteNodeLabel: func(_ context.Context, _, key string) error {
			if key == "kube.star" {
				return fmt.Errorf("%w: %q", service.ErrReservedLabel, key)
			}
			return nil
		},
	}
	r := newClusterRouter(t, &fakeCM{}, svc)

	// Unknown node maps to 404 through MapNodeError.
	w := httptestRecorder(t, r, http.MethodPatch, "/api/v1/nodes/missing/labels", `{"labels":{"team":"x"}}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing node: code=%d, want 404 body=%s", w.Code, w.Body.String())
	}

	// Invalid input maps to 400.
	w = httptestRecorder(t, r, http.MethodPatch, "/api/v1/nodes/n-1/labels", `{"labels":{"team":"x"}}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid label: code=%d, want 400 body=%s", w.Code, w.Body.String())
	}

	// A reserved key maps to 403.
	w = httptestRecorder(t, r, http.MethodDelete, "/api/v1/nodes/n-1/labels?key=kube.star", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("reserved key: code=%d, want 403 body=%s", w.Code, w.Body.String())
	}
}
